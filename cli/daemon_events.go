package cli

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/events"
)

// eventMessage is an event as the API sends it: what Docker sends today,
// and the fields that clients older than API 1.52 read.
type eventMessage struct {
	events.Message
	Status string `json:"status,omitempty"`
	ID     string `json:"id,omitempty"`
	From   string `json:"from,omitempty"`
}

// eventHub passes the daemon's events on to the clients that listen, and
// keeps the last ones for a client that asks for those since a time.
type eventHub struct {
	mu        sync.Mutex
	listeners map[chan eventMessage]struct{}
	recent    []eventMessage
}

const recentEvents = 1024

func (h *eventHub) publish(kind events.Type, action events.Action, id string, attributes map[string]string) {
	now := time.Now()
	m := eventMessage{Message: events.Message{
		Type: kind, Action: action, Actor: events.Actor{ID: id, Attributes: attributes},
		Scope: "local", Time: now.Unix(), TimeNano: now.UnixNano(),
	}}
	if kind == events.ContainerEventType || kind == events.ImageEventType {
		m.Status, m.ID = string(action), id
		if kind == events.ContainerEventType {
			m.From = attributes["image"]
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recent = append(h.recent, m)
	if len(h.recent) > recentEvents {
		h.recent = slices.Delete(h.recent, 0, len(h.recent)-recentEvents)
	}
	for listener := range h.listeners {
		select {
		case listener <- m:
		default:
			// A client that does not read loses events rather than holding
			// up the daemon.
		}
	}
}

func (h *eventHub) listen() (chan eventMessage, []eventMessage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listeners == nil {
		h.listeners = map[chan eventMessage]struct{}{}
	}
	c := make(chan eventMessage, 256)
	h.listeners[c] = struct{}{}
	return c, slices.Clone(h.recent)
}

func (h *eventHub) forget(c chan eventMessage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.listeners, c)
}

// parseEventTime reads since and until: seconds, maybe with a fraction, or
// a time in RFC 3339.
func parseEventTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	seconds, fraction, _ := strings.Cut(s, ".")
	sec, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return time.Time{}, badRequest("invalid time %q", s)
	}
	var nsec int64
	if fraction != "" {
		fraction = (fraction + "000000000")[:9]
		if nsec, err = strconv.ParseInt(fraction, 10, 64); err != nil {
			return time.Time{}, badRequest("invalid time %q", s)
		}
	}
	return time.Unix(sec, nsec), nil
}

// eventMatches applies the filters of an events request.
func eventMatches(f filters, m eventMessage) bool {
	attr := m.Actor.Attributes
	actor := func(kind events.Type) func(string) bool {
		return func(v string) bool {
			return m.Type == kind && (m.Actor.ID == v || strings.HasPrefix(m.Actor.ID, v) || attr["name"] == v)
		}
	}
	return f.match("type", func(v string) bool { return string(m.Type) == v }) &&
		f.match("event", func(v string) bool {
			return string(m.Action) == v || strings.HasPrefix(string(m.Action), v+":")
		}) &&
		f.match("container", actor(events.ContainerEventType)) &&
		f.match("network", actor(events.NetworkEventType)) &&
		f.match("volume", actor(events.VolumeEventType)) &&
		f.match("image", func(v string) bool {
			return attr["image"] == v || familiarImage(attr["image"]) == v || (m.Type == events.ImageEventType && (m.Actor.ID == v || attr["name"] == v))
		}) &&
		f.labels(attr)
}

// getEvents streams the events that the filters let through, from since
// until until, or for as long as the client listens.
func (d *daemon) getEvents(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	since, err := parseEventTime(q.Get("since"))
	if err != nil {
		return err
	}
	until, err := parseEventTime(q.Get("until"))
	if err != nil {
		return err
	}
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	listener, recent := d.events.listen()
	defer d.events.forget(listener)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	out := newFlushWriter(w)
	out.rc.Flush()
	enc := json.NewEncoder(out)
	send := func(m eventMessage) bool {
		t := time.Unix(0, m.TimeNano)
		if (!since.IsZero() && t.Before(since)) || (!until.IsZero() && t.After(until)) || !eventMatches(f, m) {
			return true
		}
		return enc.Encode(m) == nil
	}
	if !since.IsZero() {
		for _, m := range recent {
			if !send(m) {
				return nil
			}
		}
	}
	var deadline <-chan time.Time
	if !until.IsZero() {
		timer := time.NewTimer(time.Until(until))
		defer timer.Stop()
		deadline = timer.C
	}
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-d.ctx.Done():
			return nil
		case <-deadline:
			return nil
		case m := <-listener:
			if !send(m) {
				return nil
			}
		}
	}
}
