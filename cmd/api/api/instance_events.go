package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// instanceEventMessage is one server-sent event on the instance event stream.
type instanceEventMessage struct {
	Type       string `json:"type"` // ready | event | keepalive | overflow
	Seq        uint64 `json:"seq"`
	Action     string `json:"action,omitempty"`
	InstanceID string `json:"instance_id,omitempty"`
	Name       string `json:"name,omitempty"`
	State      string `json:"state,omitempty"`
	At         string `json:"at"`
}

// InstanceEventsHandler streams instance lifecycle events for every instance on
// this host as server-sent events.
//
// PROTOTYPE. The first message is "ready" and is sent only after the
// subscription is registered, so a client can list instances after receiving
// it without missing a change. Keepalives carry the latest sequence number. If
// the client falls behind and an event is dropped, the server sends "overflow"
// and closes the stream.
func (s *ApiService) InstanceEventsHandler(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	keepalive := 5 * time.Second
	if v := r.URL.Query().Get("keepalive"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 100*time.Millisecond {
			keepalive = d
		}
	}
	buffer := 0
	if v := r.URL.Query().Get("buffer"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			buffer = n
		}
	}
	// Debug knob for exercising the overflow path: sleep per event written.
	var writeDelay time.Duration
	if v := r.URL.Query().Get("debug_write_delay"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			writeDelay = d
		}
	}

	events, overflow, seq, unsubscribe := s.InstanceManager.SubscribeLifecycleEventStream(buffer)
	defer unsubscribe()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(msg instanceEventMessage) bool {
		msg.At = time.Now().UTC().Format(time.RFC3339Nano)
		data, err := json.Marshal(msg)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !send(instanceEventMessage{Type: "ready", Seq: seq}) {
		return
	}

	ticker := time.NewTicker(keepalive)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-overflow:
			send(instanceEventMessage{Type: "overflow", Seq: s.InstanceManager.LifecycleEventSeq()})
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			msg := instanceEventMessage{
				Type:       "event",
				Seq:        event.Seq,
				Action:     string(event.Action),
				InstanceID: event.InstanceID,
			}
			if event.Instance != nil {
				msg.Name = event.Instance.Name
				msg.State = string(event.Instance.State)
			}
			if !send(msg) {
				return
			}
			if writeDelay > 0 {
				time.Sleep(writeDelay)
			}
		case <-ticker.C:
			if !send(instanceEventMessage{Type: "keepalive", Seq: s.InstanceManager.LifecycleEventSeq()}) {
				return
			}
		}
	}
}
