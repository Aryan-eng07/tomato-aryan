package redis

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Key layout constants matching IMPLEMENTATION_PLAN.md section 8.
const (
	KeyRiderGeo          = "rider:geo"
	KeyRiderSeen         = "rider:seen"
	KeyDispatchWait      = "dispatch:waiting"
	KeyDeliveryRatePerKM = "config:delivery_rate_per_km_paise"
	DefaultTrackTTL      = 24 * time.Hour
	DefaultSurgeTTL      = 30 * time.Second
	RiderTrailMaxKeep    = 120
)

func KeyRiderLoc(riderID string) string    { return "rider:" + riderID + ":loc" }
func KeyRiderTrail(riderID string) string  { return "rider:" + riderID + ":trail" }
func KeyRiderOrders(riderID string) string { return "rider:" + riderID + ":orders" }
func KeyRiderStops(riderID string) string  { return "rider:" + riderID + ":stops" }
func KeyOrderTrack(orderID string) string  { return "order:" + orderID + ":track" }
func KeyOrderSeq(orderID string) string    { return "order:" + orderID + ":seq" }
func ChannelOrder(orderID string) string   { return "order:" + orderID }
func ChannelRider(riderID string) string   { return "rider:" + riderID }
func KeySurgeCell(geohash5 string) string  { return "surge:" + geohash5 }

// Connect parses redisURL, builds a go-redis client, and verifies connectivity.
func Connect(ctx context.Context, redisURL string) (*goredis.Client, error) {
	opts, err := goredis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	opts.ReadTimeout = 3 * time.Second
	opts.WriteTimeout = 3 * time.Second
	opts.DialTimeout = 5 * time.Second

	client := goredis.NewClient(opts)
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	return client, nil
}
