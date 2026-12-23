package tracking

import "time"

// SSE event name constants matching §12.1.
const (
	EventSnapshot = "snapshot"
	EventStatus   = "status"
	EventLocation = "location"
	EventETA      = "eta"
	EventEnd      = "end"
)

// Envelope is the JSON structure carried over Redis pub/sub channels.
type Envelope struct {
	Event       string    `json:"event"`
	ID          int64     `json:"id,omitempty"`
	PublishedAt time.Time `json:"published_at"`
	Data        any       `json:"data"`
}

// RiderSnapshot is the rider block inside a `snapshot` SSE event.
type RiderSnapshot struct {
	ID  string     `json:"id"`
	Lat *float64   `json:"lat,omitempty"`
	Lng *float64   `json:"lng,omitempty"`
	At  *time.Time `json:"at,omitempty"`
}

// SnapshotPayload is sent immediately on every SSE connect and reconnect.
type SnapshotPayload struct {
	OrderID        string         `json:"order_id"`
	Status         string         `json:"status"`
	DispatchStatus string         `json:"dispatch_status"`
	Rider          *RiderSnapshot `json:"rider,omitempty"`
	ETA            *ETAResult     `json:"eta,omitempty"`
	ServerTime     time.Time      `json:"server_time"`
}

// StatusPayload is emitted on every order status change.
type StatusPayload struct {
	OrderID string    `json:"order_id"`
	From    string    `json:"from,omitempty"`
	To      string    `json:"to"`
	At      time.Time `json:"at"`
	Actor   string    `json:"actor"`
}

// LocationPayload is emitted when the assigned rider pings a new position.
type LocationPayload struct {
	OrderID  string    `json:"order_id"`
	RiderID  string    `json:"rider_id"`
	Lat      float64   `json:"lat"`
	Lng      float64   `json:"lng"`
	Heading  float64   `json:"heading"`
	SpeedKmh float64   `json:"speed_kmh"`
	At       time.Time `json:"at"`
}

// EndPayload signals the stream is complete (DELIVERED or CANCELLED).
type EndPayload struct {
	OrderID string `json:"order_id"`
	Status  string `json:"status"`
}
