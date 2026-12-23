package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/utils/httputil"
)

type outgoing struct {
	delivery
	Part int
}

var noMentions = &api.AllowedMentions{Parse: []api.AllowedMentionType{}}

const discordLimit = 2000

func discordParts(text string) []string {
	var parts []string
	units := 0
	start := 0
	for i, r := range text {
		size := utf16.RuneLen(r)
		if units+size > discordLimit {
			if strings.TrimSpace(text[start:i]) != "" {
				parts = append(parts, text[start:i])
			}
			start = i
			units = 0
		}
		units += size
	}
	if strings.TrimSpace(text[start:]) != "" {
		parts = append(parts, text[start:])
	}
	return parts
}

func (b *discordBot) sendDM(ctx context.Context, id string, part int, content string) error {
	channel, err := b.ownerDM(ctx)
	if err != nil {
		return err
	}

	// Arikawa's SendMessageData doesn't expose enforce_nonce.
	payload := object{
		"content":          content,
		"allowed_mentions": noMentions,
		"nonce":            digest(fmt.Sprintf("%s:%d", id, part))[:25],
		"enforce_nonce":    true,
	}
	return b.client.WithContext(ctx).FastRequest("POST",
		api.EndpointChannels+channel.String()+"/messages",
		httputil.WithJSONBody(payload),
	)
}

func (b *discordBot) deliverReplies() {
	for range time.Tick(time.Second) {
		if err := b.deliverNextReply(); err != nil {
			log.Print("couldn't update the Discord queue")
		}
	}
}

func (s *state) awaitingDMReply(now time.Time) bool {
	for id, e := range s.Events {
		if !e.Discord || e.Interaction != nil || now.Sub(e.Timestamp) >= 2*time.Minute {
			continue
		}
		if _, replied := s.Replies[id]; replied {
			continue
		}
		for subID, d := range e.Deliveries {
			if now.Before(s.Subscriptions[subID].Expires) && (d.Status == "pending" || d.Status == "accepted") {
				return true
			}
		}
	}
	return false
}

func (b *discordBot) updateTyping(waiting bool) {
	if !waiting {
		b.nextTyping = time.Time{}
		return
	}
	if time.Now().Before(b.nextTyping) {
		return
	}

	b.nextTyping = time.Now().Add(8 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	channel, err := b.ownerDM(ctx)
	if err != nil || b.client.WithContext(ctx).Typing(channel) != nil {
		log.Print("couldn't send the Discord typing indicator")
	}
}

func (b *discordBot) deliverNextReply() error {
	var next reply
	var target, expired *interaction
	var waiting bool
	err := transaction(func(s *state) error {
		now := time.Now()
		waiting = s.awaitingDMReply(now)
		expired = s.expiredInteraction(now)
		for _, m := range s.Replies {
			if m.Discord == nil || m.Discord.Status != "pending" || now.Before(m.Discord.Next) {
				continue
			}
			if next.Discord == nil || m.Received.Before(next.Received) {
				next = m
			}
		}
		if e := s.Events[next.MessageID]; e != nil {
			target = e.Interaction
		}
		return nil
	})
	if err != nil {
		return err
	}
	// Posting a DM clears the indicator, even if another reply is still due.
	b.updateTyping(waiting && (next.Discord == nil || target != nil))
	if expired != nil {
		b.notifyInteraction(expired.Token, "I haven't heard back yet. I'll DM you if a reply arrives.")
	}
	if next.Discord == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var sendErr error
	complete := true
	if target != nil {
		sendErr = b.editInteraction(ctx, target.Token, next.Text)
	} else {
		parts := discordParts(next.Text)
		part := next.Discord.Part
		sendErr = b.sendDM(ctx, next.MessageID, part, parts[part])
		complete = part+1 == len(parts)
	}
	return transaction(func(s *state) error {
		d := s.Replies[next.MessageID].Discord
		if d.Status != "pending" {
			return nil
		}
		d.finishPart(complete, sendErr)
		if target != nil && d.Status != "pending" {
			s.Events[next.MessageID].Interaction = nil
		}
		return nil
	})
}

func (d *outgoing) finishPart(complete bool, err error) {
	if err == nil {
		d.Part++
		d.Attempts = 0
		if complete {
			d.Status = "sent"
		}
		return
	}

	var failure *httputil.HTTPError
	d.Attempts++
	if errors.As(err, &failure) && failure.Status >= 400 && failure.Status < 500 && failure.Status != 429 {
		d.Status = fmt.Sprintf("failed (%d)", failure.Status)
	} else if d.Attempts >= maxAttempts {
		d.Status = "exhausted"
	} else {
		d.Next = time.Now().UTC().Add(time.Second << d.Attempts)
	}
	log.Printf("Discord delivery attempt %d: %s", d.Attempts, d.Status)
}
