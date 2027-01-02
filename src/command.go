package src

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/gateway"
	"github.com/diamondburned/arikawa/v3/utils/httputil"
	"github.com/diamondburned/arikawa/v3/utils/json/option"
	"github.com/diamondburned/arikawa/v3/utils/sendpart"
)

const (
	commandName = "dot"
	userInstall = 1
)

type interaction struct {
	Token    string
	Deadline time.Time
	FileURL  string `json:",omitempty"`
}

func (b *discordBot) registerCommand(ctx context.Context) error {
	// Arikawa's CreateCommandData doesn't include install types or contexts.
	command := object{
		"name":              commandName,
		"description":       "Ask your dot a question",
		"type":              discord.ChatInputCommand,
		"integration_types": []int{userInstall},
		"contexts":          []int{0, 1, 2}, // Servers, bot DMs and other private chats
		"options": []object{
			{
				"name":        "message",
				"description": "What do you want to send?",
				"type":        discord.StringOptionType,
				"required":    true,
				"max_length":  4000,
			},
			{
				"name":        "file",
				"description": "An image up to 8 MiB or a text file up to 64 KiB",
				"type":        discord.AttachmentOptionType,
			},
			{
				"name":        "ephemeral",
				"description": "Only show the reply to you",
				"type":        discord.BooleanOptionType,
			},
		},
	}
	var registered discord.Command
	err := b.client.WithContext(ctx).RequestJSON(
		&registered, "POST", api.EndpointApplications+b.App.String()+"/commands",
		httputil.WithJSONBody(command),
	)
	if err != nil || !registered.ID.IsValid() {
		return errors.New("couldn't register /dot, check User Install and the applications.commands scope")
	}
	b.command = registered.ID
	return nil
}

func (b *discordBot) onInteraction(e *gateway.InteractionCreateEvent) {
	if e.AppID != b.App || !b.isOwner(e.Sender()) {
		return
	}
	cmd, ok := e.Data.(*discord.CommandInteraction)
	if !ok || cmd.ID != b.command || cmd.Name != commandName {
		return
	}
	var options struct {
		Message   string `discord:"message"`
		Ephemeral bool   `discord:"ephemeral?"`
	}
	if err := cmd.Options.Unmarshal(&options); err != nil {
		return
	}

	response := api.InteractionResponse{Type: api.DeferredMessageInteractionWithSource}
	if options.Ephemeral {
		response.Data = &api.InteractionResponseData{Flags: discord.EphemeralMessage}
	}

	if err := b.acknowledge(e, response); err != nil {
		age := time.Since(e.ID.Time()).Round(time.Millisecond)
		log.Printf("couldn't acknowledge /dot after %s (ephemeral=%t): %s",
			age, options.Ephemeral, interactionError(err, e.Token))
		return
	}

	m := message{ID: e.ID.String(), Text: options.Message}
	target := &interaction{Token: e.Token, Deadline: e.ID.Time().Add(14 * time.Minute)}

	var attachments []attachment
	if opt := cmd.Options.Find("file"); opt.Type != 0 {
		// Arikawa's Options.Unmarshal doesn't support attachment IDs.
		id, err := opt.SnowflakeValue()
		file, ok := cmd.Resolved.Attachments[discord.AttachmentID(id)]
		if err != nil || !ok || file.URL == "" {
			b.notifyInteraction(target.Token, "I couldn't find that attachment. Try uploading it again.")
			return
		}
		if file.Size > attachmentLimit {
			b.notifyInteraction(target.Token, "That file is too large. Send an image up to 8 MiB or a text file up to 64 KiB.")
			return
		}
		target.FileURL = file.URL
		attachments = append(attachments, attachmentInfo(file))
	}

	if err := enqueue(m, true, target, attachments...); err != nil {
		b.notifyInteraction(target.Token, "I couldn't forward that message. Check the DiscordDotBridge subscription.")
	}
}

func (b *discordBot) acknowledge(e *gateway.InteractionCreateEvent, response api.InteractionResponse) error {
	// Discord gives us three seconds. Reserve time for a second attempt if the first stalls.
	deadline := e.ID.Time().Add(2800 * time.Millisecond)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()

	client := b.client.WithContext(ctx)
	client.Retries = 1
	client.Timeout = time.Until(deadline) / 2
	err := client.RespondInteraction(e.ID, e.Token, response)
	if err == nil {
		return nil
	}

	var failure *httputil.HTTPError
	if errors.As(err, &failure) {
		status := failure.Status
		if status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout {
			return err
		}
	}

	select {
	case <-ctx.Done():
		return err
	case <-time.After(100 * time.Millisecond):
	}

	log.Printf("retrying /dot acknowledgement: %s", interactionError(err, e.Token))
	client.Timeout = 0
	err = client.RespondInteraction(e.ID, e.Token, response)
	if errors.As(err, &failure) && failure.Code == 40060 {
		// Discord received the first acknowledgement but we missed its response.
		return nil
	}
	return err
}

func interactionError(err error, token string) string {
	var failure *httputil.HTTPError
	if errors.As(err, &failure) {
		return fmt.Sprintf("HTTP %d, Discord %d: %s", failure.Status, failure.Code, failure.Message)
	}
	// Network errors can include the interaction token in the request URL.
	return strings.ReplaceAll(err.Error(), token, "[redacted]")
}

func (b *discordBot) editInteraction(ctx context.Context, token, text string) error {
	data := api.EditInteractionResponseData{AllowedMentions: noMentions}
	if len(utf16.Encode([]rune(text))) <= discordLimit {
		data.Content = option.NewNullableString(text)
	} else {
		// Editing the same response is safe to retry, even after a restart.
		data.Files = []sendpart.File{{Name: "reply.txt", Reader: strings.NewReader(text)}}
	}
	_, err := b.client.WithContext(ctx).EditInteractionResponse(b.App, token, data)
	return err
}

func (b *discordBot) notifyInteraction(token, text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.editInteraction(ctx, token, text); err != nil {
		log.Printf("couldn't update the /dot response: %s", interactionError(err, token))
	}
}

func (s *state) expiredInteraction(now time.Time) *interaction {
	for _, e := range s.Events {
		if e.Interaction != nil && !now.Before(e.Interaction.Deadline) {
			target := e.Interaction
			e.Interaction = nil
			return target
		}
	}
	return nil
}
