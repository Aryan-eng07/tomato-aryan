package ops

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tomato-live/tomato/internal/platform/metrics"
)

// InvariantReport is returned by GET /api/ops/invariants and asserted in every race test.
type InvariantReport struct {
	OK         bool             `json:"ok"`
	Violations map[string][]any `json:"violations"`
}

var invariantQueries = []struct {
	name  string
	query string
}{
	{
		name:  "I1_multiple_accepted_offers",
		query: `SELECT order_id::text FROM dispatch_offers WHERE status = 'ACCEPTED' GROUP BY order_id HAVING count(*) > 1`,
	},
	{
		name: "I2_rider_load_mismatch_or_over_capacity",
		query: `SELECT r.id::text FROM riders r
			LEFT JOIN orders o ON o.rider_id = r.id AND o.status IN ('READY','PICKED_UP')
			GROUP BY r.id HAVING count(o.id) <> max(r.active_load) OR count(o.id) > max(r.capacity)`,
	},
	{
		name: "I3_assigned_order_missing_accepted_offer",
		query: `SELECT o.id::text FROM orders o
			LEFT JOIN dispatch_offers f ON f.order_id = o.id AND f.status = 'ACCEPTED' AND f.rider_id = o.rider_id
			WHERE o.rider_id IS NOT NULL AND o.status IN ('READY','PICKED_UP','DELIVERED') AND f.id IS NULL`,
	},
	{
		name:  "I4_offer_accepted_after_deadline",
		query: `SELECT id::text FROM dispatch_offers WHERE status = 'ACCEPTED' AND responded_at > expires_at`,
	},
	{
		name:  "I5_unpaid_order_past_placed",
		query: `SELECT id::text FROM orders WHERE status NOT IN ('PLACED','CANCELLED') AND payment_status <> 'PAID'`,
	},
	{
		name:  "I6_multiple_succeeded_payments",
		query: `SELECT order_id::text FROM payments WHERE status = 'SUCCEEDED' GROUP BY order_id HAVING count(*) > 1`,
	},
}

// CheckInvariants executes all six correctness invariant queries (I1–I6 from §7).
func CheckInvariants(ctx context.Context, pool *pgxpool.Pool, m *metrics.Metrics) (InvariantReport, error) {
	report := InvariantReport{
		OK:         true,
		Violations: make(map[string][]any, len(invariantQueries)),
	}
	for _, iq := range invariantQueries {
		rows, err := pool.Query(ctx, iq.query)
		if err != nil {
			return report, err
		}
		found := make([]any, 0)
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				found = append(found, id)
			}
		}
		rows.Close()
		report.Violations[iq.name] = found
		if len(found) > 0 {
			report.OK = false
		}
		if m != nil {
			m.InvariantViolations.WithLabelValues(iq.name).Set(float64(len(found)))
		}
	}
	return report, nil
}
