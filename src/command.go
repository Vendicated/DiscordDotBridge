package src

import (
	"context"
	"errors"
	"log"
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

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	err := b.client.WithContext(ctx).RespondInteraction(e.ID, e.Token, response)
	if err != nil {
		log.Print("couldn't acknowledge /dot")
		return
	}

	m := message{ID: e.ID.String(), Text: options.Message}
	target := &interaction{Token: e.Token, Deadline: e.ID.Time().Add(14 * time.Minute)}
	if err := enqueue(m, true, target); err != nil {
		b.notifyInteraction(target.Token, "I couldn't forward that message. Check the DiscordDotBridge subscription.")
	}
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
		log.Print("couldn't update the /dot response")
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
