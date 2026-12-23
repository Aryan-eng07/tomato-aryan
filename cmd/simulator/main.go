package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/tomato-live/tomato/internal/payments"
	"github.com/tomato-live/tomato/internal/platform/geo"
)

type actorSet struct {
	Riders []struct {
		ID       string  `json:"id"`
		Token    string  `json:"token"`
		Capacity int     `json:"capacity"`
		Lat      float64 `json:"lat"`
		Lng      float64 `json:"lng"`
	} `json:"riders"`
	Restaurants []struct {
		ID    string  `json:"id"`
		Token string  `json:"token"`
		Lat   float64 `json:"lat"`
		Lng   float64 `json:"lng"`
	} `json:"restaurants"`
	Customers []struct {
		ID    string  `json:"id"`
		Token string  `json:"token"`
		Lat   float64 `json:"lat"`
		Lng   float64 `json:"lng"`
	} `json:"customers"`
}

type summary struct {
	Profile            string         `json:"profile"`
	OrdersCreated      int64          `json:"orders_created"`
	DuplicatesReplayed int64          `json:"duplicates_replayed"`
	WebhooksSent       int64          `json:"webhooks_sent"`
	DuplicateWebhooks  int64          `json:"duplicate_webhooks"`
	OffersAccepted     int64          `json:"offers_accepted"`
	OffersExpired      int64          `json:"offers_expired"`
	OffersRejected     int64          `json:"offers_rejected"`
	DoubleAssignments  int64          `json:"double_assignments"`
	CapacityViolations int64          `json:"capacity_violations"`
	DeliveredCount     int64          `json:"delivered_count"`
	StillUnassigned    int64          `json:"still_unassigned"`
	ReadyToAssignP50MS int64          `json:"ready_to_assign_p50_ms"`
	ReadyToAssignP95MS int64          `json:"ready_to_assign_p95_ms"`
	SSELagP95MS        int64          `json:"sse_lag_p95_ms"`
	InvariantsOK       *bool          `json:"invariants_ok,omitempty"`
}

func main() {
	baseURL := flag.String("base-url", "http://localhost:8080", "Target Tomato Live base URL")
	profile := flag.String("profile", "eval300", "Simulation profile: quick | g2 | eval300")
	webhookSecret := flag.String("webhook-secret", "whsec_aiopen_r2_test", "Webhook signing secret")
	adminToken := flag.String("admin-token", "", "Optional admin JWT to query /api/ops/invariants")
	latePct := flag.Int("late-accept-pct", 10, "Percent of offers where rider accepts after deadline")
	rejectPct := flag.Int("reject-pct", 5, "Percent of offers rejected by rider")
	silentPct := flag.Int("silent-rider-pct", 5, "Percent of riders that stop pinging")
	prepScale := flag.Float64("prep-scale", 0.1, "Prep time scaling factor")
	sseSample := flag.Int("sse-sample", 20, "Number of orders to track via SSE")
	flag.Parse()

	base := strings.TrimRight(*baseURL, "/")
	numOrders, numRiders, numRest, numCust, releaseDur := 300, 100, 20, 200, 2*time.Minute
	switch *profile {
	case "quick":
		numOrders, numRiders, numRest, numCust, releaseDur = 40, 20, 5, 25, 15*time.Second
	case "g2":
		numOrders, numRiders, numRest, numCust, releaseDur = 200, 100, 15, 150, 90*time.Second
	case "eval300":
		numOrders, numRiders, numRest, numCust, releaseDur = 300, 100, 20, 200, 2*time.Minute
	default:
		fmt.Fprintf(os.Stderr, "unknown profile %q\n", *profile)
		os.Exit(2)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	near := geo.Point{Lat: 12.9716, Lng: 77.5946}

	actorsBody, _ := json.Marshal(map[string]any{
		"riders":         numRiders,
		"restaurants":    numRest,
		"customers":      numCust,
		"near":           near,
		"rider_capacity": 2,
	})
	resp, err := client.Post(base+"/api/eval/actors", "application/json", bytes.NewReader(actorsBody))
	if err != nil {
		fmt.Fprintf(os.Stderr, "create actors failed: %v\n", err)
		os.Exit(1)
	}
	var actors actorSet
	if err := json.NewDecoder(resp.Body).Decode(&actors); err != nil {
		fmt.Fprintf(os.Stderr, "decode actors failed: %v\n", err)
		os.Exit(1)
	}
	_ = resp.Body.Close()

	ctx, cancel := context.WithTimeout(context.Background(), releaseDur+3*time.Minute)
	defer cancel()

	var (
		sum          summary
		mu           sync.Mutex
		readyTimes   = make(map[string]time.Time)
		assignLatMS  []int64
		sseLagMS     []int64
		orderAssigns = make(map[string]int)
		riderLoads   = make(map[string]int)
		allOrderIDs  []string
	)
	sum.Profile = *profile

	// Start rider goroutines.
	var riderWG sync.WaitGroup
	for i, rd := range actors.Riders {
		riderWG.Add(1)
		silent := (i*100)/len(actors.Riders) < *silentPct
		go func(idx int, id, token string, capVal int, startLat, startLng float64, goSilent bool) {
			defer riderWG.Done()
			pos := geo.OffsetMeters(geo.Point{Lat: startLat, Lng: startLng}, 100+rand.Float64()*2000, rand.Float64()*360)
			pingTicker := time.NewTicker(5 * time.Second)
			pollTicker := time.NewTicker(1 * time.Second)
			defer pingTicker.Stop()
			defer pollTicker.Stop()
			startAt := time.Now()
			seenOffers := make(map[string]bool)

			ping := func() {
				b, _ := json.Marshal(map[string]any{"lat": pos.Lat, "lng": pos.Lng, "speed_kmh": 25})
				req, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/riders/"+id+"/location", bytes.NewReader(b))
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				if r, err := client.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, r.Body)
					_ = r.Body.Close()
				}
			}
			ping()

			for {
				select {
				case <-ctx.Done():
					return
				case <-pingTicker.C:
					if goSilent && time.Since(startAt) > 20*time.Second {
						continue
					}
					pos = geo.OffsetMeters(pos, 35, rand.Float64()*360)
					ping()
				case <-pollTicker.C:
					req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/riders/"+id+"/offers", nil)
					req.Header.Set("Authorization", "Bearer "+token)
					r, err := client.Do(req)
					if err != nil {
						continue
					}
					var body struct {
						Offers []struct {
							OfferID string `json:"offer_id"`
							OrderID string `json:"order_id"`
						} `json:"offers"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					_ = r.Body.Close()

					for _, off := range body.Offers {
						if seenOffers[off.OfferID] {
							continue
						}
						seenOffers[off.OfferID] = true
						roll := rand.IntN(100)
						if roll < *rejectPct {
							rejReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/riders/"+id+"/offers/"+off.OfferID+"/reject", nil)
							rejReq.Header.Set("Authorization", "Bearer "+token)
							if rr, err := client.Do(rejReq); err == nil {
								if rr.StatusCode == 200 {
									atomic.AddInt64(&sum.OffersRejected, 1)
								}
								_, _ = io.Copy(io.Discard, rr.Body)
								_ = rr.Body.Close()
							}
							continue
						}
						delay := time.Duration(100+rand.IntN(1500)) * time.Millisecond
						if roll < *rejectPct+*latePct {
							delay = 31 * time.Second
						}
						go func(offerID, orderID string, wait time.Duration) {
							select {
							case <-ctx.Done():
								return
							case <-time.After(wait):
							}
							accReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/riders/"+id+"/offers/"+offerID+"/accept", nil)
							accReq.Header.Set("Authorization", "Bearer "+token)
							ar, err := client.Do(accReq)
							if err != nil {
								return
							}
							code := ar.StatusCode
							_, _ = io.Copy(io.Discard, ar.Body)
							_ = ar.Body.Close()

							if code == 409 {
								atomic.AddInt64(&sum.OffersExpired, 1)
								return
							}
							if code != 200 {
								return
							}
							atomic.AddInt64(&sum.OffersAccepted, 1)
							mu.Lock()
							orderAssigns[orderID]++
							if orderAssigns[orderID] > 1 {
								atomic.AddInt64(&sum.DoubleAssignments, 1)
							}
							riderLoads[id]++
							if riderLoads[id] > capVal {
								atomic.AddInt64(&sum.CapacityViolations, 1)
							}
							if rt, ok := readyTimes[orderID]; ok {
								assignLatMS = append(assignLatMS, time.Since(rt).Milliseconds())
							}
							mu.Unlock()

							// Simulate pickup & delivery.
							time.Sleep(time.Duration(1500.0**prepScale) * time.Millisecond)
							postStatus(client, base, orderID, token, "PICKED_UP")
							time.Sleep(time.Duration(2500.0**prepScale) * time.Millisecond)
							if postStatus(client, base, orderID, token, "DELIVERED") == 200 {
								atomic.AddInt64(&sum.DeliveredCount, 1)
							}
							mu.Lock()
							riderLoads[id]--
							mu.Unlock()
						}(off.OfferID, off.OrderID, delay)
					}
				}
			}
		}(i, rd.ID, rd.Token, rd.Capacity, rd.Lat, rd.Lng, silent)
	}

	// Release orders evenly across releaseDur.
	var orderWG sync.WaitGroup
	interval := releaseDur / time.Duration(numOrders)
	for i := 0; i < numOrders; i++ {
		orderWG.Add(1)
		go func(idx int) {
			defer orderWG.Done()
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(idx) * interval):
			}
			cust := actors.Customers[idx%len(actors.Customers)]
			rest := actors.Restaurants[idx%len(actors.Restaurants)]
			idemKey := fmt.Sprintf("sim-%s-%d", *profile, idx)
			payload, _ := json.Marshal(map[string]any{
				"restaurant_id": rest.ID,
				"items":         []map[string]any{{"name": "Sim Dish", "quantity": 1, "price": 200}},
				"dropoff":       map[string]any{"lat": cust.Lat, "lng": cust.Lng},
			})

			orderID, total, ok := createOrder(client, base, cust.Token, idemKey, payload)
			if !ok {
				return
			}
			atomic.AddInt64(&sum.OrdersCreated, 1)
			mu.Lock()
			allOrderIDs = append(allOrderIDs, orderID)
			mu.Unlock()

			// 5% deliberate duplicate create with same Idempotency-Key.
			if idx%20 == 0 {
				if dupID, _, dupOK := createOrder(client, base, cust.Token, idemKey, payload); dupOK && dupID == orderID {
					atomic.AddInt64(&sum.DuplicatesReplayed, 1)
				}
			}

			// Optional SSE tracking lag sampler.
			if idx < *sseSample {
				go sampleSSE(ctx, base, orderID, cust.Token, &mu, &sseLagMS)
			}

			// Send signed payment webhook (+ 5% deliberate duplicate).
			evtID := "evt_sim_" + uuid.NewString()
			sendWebhook(client, base, *webhookSecret, evtID, orderID, total)
			atomic.AddInt64(&sum.WebhooksSent, 1)
			if idx%20 == 1 {
				sendWebhook(client, base, *webhookSecret, evtID, orderID, total)
				atomic.AddInt64(&sum.DuplicateWebhooks, 1)
			}

			// Scaled prep delay then READY.
			time.Sleep(time.Duration(500.0**prepScale) * time.Millisecond)
			if postStatus(client, base, orderID, rest.Token, "READY") == 200 {
				mu.Lock()
				readyTimes[orderID] = time.Now()
				mu.Unlock()
			}
		}(i)
	}

	orderWG.Wait()
	// Give riders a drain window to finish deliveries.
	drain := 25 * time.Second
	if *profile == "eval300" || *profile == "g2" {
		drain = 45 * time.Second
	}
	time.Sleep(drain)
	cancel()
	riderWG.Wait()

	// Check how many orders remain unassigned.
	for _, oid := range allOrderIDs {
		mu.Lock()
		n := orderAssigns[oid]
		mu.Unlock()
		if n == 0 {
			sum.StillUnassigned++
		}
	}
	sum.ReadyToAssignP50MS = percentile(assignLatMS, 50)
	sum.ReadyToAssignP95MS = percentile(assignLatMS, 95)
	sum.SSELagP95MS = percentile(sseLagMS, 95)

	if *adminToken != "" {
		req, _ := http.NewRequest(http.MethodGet, base+"/api/ops/invariants", nil)
		req.Header.Set("Authorization", "Bearer "+*adminToken)
		if r, err := client.Do(req); err == nil {
			var inv struct {
				OK bool `json:"ok"`
			}
			if json.NewDecoder(r.Body).Decode(&inv) == nil {
				sum.InvariantsOK = &inv.OK
			}
			_ = r.Body.Close()
		}
	}

	out, _ := json.MarshalIndent(sum, "", "  ")
	fmt.Println(string(out))
}

func createOrder(client *http.Client, base, token, idemKey string, body []byte) (string, float64, bool) {
	req, _ := http.NewRequest(http.MethodPost, base+"/api/orders", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Idempotency-Key", idemKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 && resp.StatusCode != 200 {
		return "", 0, false
	}
	var res struct {
		ID    string  `json:"id"`
		Total float64 `json:"total"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		return "", 0, false
	}
	return res.ID, res.Total, true
}

func sendWebhook(client *http.Client, base, secret, eventID, orderID string, amount float64) {
	raw, _ := json.Marshal(map[string]any{
		"id":   eventID,
		"type": "payment.succeeded",
		"data": map[string]any{
			"order_id": orderID,
			"amount":   amount,
		},
	})
	sig := payments.FormatSignatureHeader(secret, time.Now().UTC().Unix(), raw)
	req, _ := http.NewRequest(http.MethodPost, base+"/api/payments/webhook", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Signature", sig)
	if r, err := client.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
}

func postStatus(client *http.Client, base, orderID, token, status string) int {
	b, _ := json.Marshal(map[string]string{"status": status})
	req, _ := http.NewRequest(http.MethodPost, base+"/api/orders/"+orderID+"/status", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	r, err := client.Do(req)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, r.Body)
	_ = r.Body.Close()
	return r.StatusCode
}

func sampleSSE(ctx context.Context, base, orderID, token string, mu *sync.Mutex, lags *[]int64) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/orders/"+orderID+"/track", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 0}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			var payload struct {
				At *time.Time `json:"at"`
			}
			if json.Unmarshal([]byte(line[6:]), &payload) == nil && payload.At != nil {
				lag := time.Since(*payload.At).Milliseconds()
				if lag >= 0 && lag < 60000 {
					mu.Lock()
					*lags = append(*lags, lag)
					mu.Unlock()
				}
			}
		}
	}
}

func percentile(vals []int64, p int) int64 {
	if len(vals) == 0 {
		return 0
	}
	cp := make([]int64, len(vals))
	copy(cp, vals)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(math.Ceil(float64(p)/100.0*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}
