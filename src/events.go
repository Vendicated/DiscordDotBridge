package src

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const eventName = "message.created"

type subscription struct {
	ID            string
	URL           string
	Key           []byte
	PreviousKey   []byte
	RotateUntil   time.Time
	VerifiedUntil time.Time
	Expires       time.Time
}

type envelope struct {
	ID        string          `json:"eventId"`
	Name      string          `json:"name"`
	Timestamp time.Time       `json:"timestamp"`
	Data      incomingMessage `json:"data"`
	Cursor    *string         `json:"cursor"`
}

type event struct {
	Discord     bool         `json:"discord,omitempty"`
	Command     bool         `json:"command,omitempty"`
	Revoked     bool         `json:"revoked,omitempty"`
	Interaction *interaction `json:"interaction,omitempty"`
	envelope
	Deliveries map[string]*delivery `json:"deliveries"`
}

type message struct {
	ID   string `json:"message_id"`
	Text string `json:"text"`
}

type incomingMessage struct {
	message
	Attachments []attachment `json:"attachments,omitempty"`
}

type delivery struct {
	Status   string
	Attempts int
	Next     time.Time
}

func (s *state) stop(id, reason string) {
	delete(s.Subscriptions, id)
	for _, e := range s.Events {
		d := e.Deliveries[id]
		if d != nil && d.Status == "pending" {
			d.Status = reason
		}
	}
}

func (s *state) expire(now time.Time) {
	if !now.Before(s.Auth.Refresh.Until) {
		for id := range s.Subscriptions {
			s.stop(id, "revoked")
		}
	}
	for id, sub := range s.Subscriptions {
		if !now.Before(sub.Expires) {
			s.stop(id, "expired")
		} else if sub.PreviousKey != nil && !now.Before(sub.RotateUntil) {
			sub.PreviousKey = nil
			s.Subscriptions[id] = sub
		}
	}
}

var subscriptionLock sync.Mutex

func subscribe(ctx context.Context, token string, params json.RawMessage, remove bool) (any, error) {
	var p struct {
		Name      string
		Arguments map[string]any
		Delivery  struct{ Mode, URL, Secret string }
		TTLms     *int64
		Cursor    *string
	}
	if json.Unmarshal(params, &p) != nil || p.Name != eventName || len(p.Arguments) != 0 ||
		p.Delivery.Mode != "webhook" || !validCallback(p.Delivery.URL) || p.Cursor != nil {
		return nil, invalidParams
	}
	// There's one authenticated owner and the only supported argument object is {}.
	id := "sub_" + digest("owner\x00"+p.Delivery.URL+"\x00"+eventName+"\x00{}")
	subscriptionLock.Lock()
	defer subscriptionLock.Unlock()

	var sub subscription
	err := authenticated(token, func(s *state) error {
		if remove {
			s.stop(id, "unsubscribed")
		} else {
			sub = s.Subscriptions[id]
		}
		return nil
	})
	if err != nil || remove {
		return object{}, err
	}

	lifetime := 24 * time.Hour
	if p.TTLms != nil {
		if *p.TTLms <= 0 {
			return nil, invalidParams
		}
		lifetime = time.Duration(min(*p.TTLms, lifetime.Milliseconds())) * time.Millisecond
	}
	raw, ok := strings.CutPrefix(p.Delivery.Secret, "whsec_")
	key, err := base64.StdEncoding.Strict().DecodeString(raw)
	if !ok || err != nil || len(key) < 24 || len(key) > 64 || base64.StdEncoding.EncodeToString(key) != raw {
		return nil, invalidParams
	}
	if sub.Key != nil && !bytes.Equal(sub.Key, key) {
		sub.PreviousKey = sub.Key
		sub.RotateUntil = time.Now().UTC().Add(5 * time.Minute)
	}
	sub.ID = id
	sub.URL = p.Delivery.URL
	sub.Key = key
	if !time.Now().Before(sub.VerifiedUntil) {
		if reason := sub.verify(ctx); reason != "" {
			return nil, &rpcError{-32015, "Callback verification failed", object{"reason": reason}}
		}
		sub.VerifiedUntil = time.Now().UTC().Add(time.Hour)
	}
	sub.Expires = time.Now().UTC().Add(lifetime)
	err = authenticated(token, func(s *state) error {
		s.Subscriptions[id] = sub
		return nil
	})
	return object{
		"id":            id,
		"refreshBefore": sub.Expires,
		"cursor":        nil,
		"truncated":     false,
	}, err
}

var messageID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)

func (m message) valid(allowEmpty bool) bool {
	return messageID.MatchString(m.ID) && (allowEmpty || strings.TrimSpace(m.Text) != "") &&
		utf8.ValidString(m.Text) && utf8.RuneCountInString(m.Text) <= 4000
}

func enqueue(m message, fromDiscord bool, target *interaction, attachments ...attachment) error {
	if !m.valid(len(attachments) > 0) || strings.HasPrefix(m.ID, "proactive-") {
		return errors.New("use a short alphanumeric ID without the proactive- prefix and 1 to 4000 characters of text")
	}
	return transaction(func(s *state) error {
		s.expire(time.Now())
		if old := s.Events[m.ID]; old != nil {
			if old.Discord != fromDiscord || old.Data.message != m || !slices.Equal(old.Data.Attachments, attachments) {
				return errors.New("this message ID already has different content")
			}
			return nil
		}
		if len(s.Subscriptions) == 0 {
			return errors.New("no active subscription")
		}
		e := &event{
			Discord:     fromDiscord,
			Command:     target != nil,
			Interaction: target,
			envelope: envelope{
				ID:        "evt_" + m.ID,
				Name:      eventName,
				Timestamp: time.Now().UTC(),
				Data:      incomingMessage{message: m, Attachments: attachments},
			},
			Deliveries: make(map[string]*delivery),
		}
		for id := range s.Subscriptions {
			e.Deliveries[id] = &delivery{Status: "pending"}
		}
		s.Events[m.ID] = e
		return nil
	})
}

const maxAttempts = 6

func deliverEvents() {
	for {
		sent, err := deliverNext()
		if err != nil {
			log.Print("couldn't update the delivery queue")
		}
		if !sent || err != nil {
			time.Sleep(time.Second)
		}
	}
}

func deliverNext() (bool, error) {
	var sub subscription
	var pending *event
	err := transaction(func(s *state) error {
		now := time.Now().UTC()
		s.expire(now)
		for _, e := range s.Events {
			for id, d := range e.Deliveries {
				if d.Status != "pending" || now.Before(d.Next) {
					continue
				}
				if d.Attempts >= maxAttempts {
					d.Status = "exhausted"
					continue
				}
				if pending == nil || e.Timestamp.Before(pending.Timestamp) {
					pending = e
					sub = s.Subscriptions[id]
				}
			}
		}
		if pending != nil {
			d := pending.Deliveries[sub.ID]
			d.Attempts++
			d.Next = now.Add(time.Second << d.Attempts)
		}
		return nil
	})
	if err != nil || pending == nil {
		return false, err
	}
	if !time.Now().Before(sub.Expires) {
		return false, nil
	}

	body, err := json.Marshal(pending.envelope)
	if err != nil {
		return false, err
	}
	resp, reason := sub.post(context.Background(), pending.ID, body)
	status := 0
	if resp != nil {
		resp.Body.Close()
		status = resp.StatusCode
		reason = http.StatusText(status)
	}
	log.Printf("webhook attempt %d: %d %s", pending.Deliveries[sub.ID].Attempts, status, reason)
	return true, transaction(func(s *state) error {
		d := s.Events[pending.Data.ID].Deliveries[sub.ID]
		if d.Status != "pending" {
			return nil
		}
		switch {
		case status >= 200 && status < 300:
			d.Status = "accepted"
		case status == 410:
			s.stop(sub.ID, "gone")
		case status == 0 || status == 408 || status == 429 || status >= 500:
			if d.Attempts >= maxAttempts {
				d.Status = "exhausted"
			} else {
				d.Next = time.Now().UTC().Add(time.Second << d.Attempts)
			}
		default:
			d.Status = fmt.Sprintf("failed (%d)", status)
		}
		return nil
	})
}
