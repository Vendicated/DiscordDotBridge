package src

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/diamondburned/arikawa/v3/api"
	"github.com/diamondburned/arikawa/v3/discord"
	"github.com/diamondburned/arikawa/v3/gateway"
	"github.com/diamondburned/arikawa/v3/session"
	"github.com/diamondburned/arikawa/v3/utils/ws"
)

type discordIdentity struct {
	App   discord.AppID
	Owner discord.UserID
}

type discordBot struct {
	discordIdentity
	client     *api.Client
	command    discord.CommandID
	dmLock     sync.Mutex
	dm         discord.ChannelID
	nextTyping time.Time
}

func startDiscord(token string) (*discordBot, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ws.WSError = func(error) {
		log.Print("Discord gateway error")
	}
	id := gateway.DefaultIdentifier("Bot " + token)
	id.AddIntents(gateway.IntentDirectMessages)
	id.Presence = &gateway.UpdatePresenceCommand{
		Status:     discord.OnlineStatus,
		Activities: []discord.Activity{},
	}
	conn := session.NewWithIdentifier(id)
	var app discord.Application
	if err := conn.WithContext(ctx).RequestJSON(&app, "GET", api.EndpointApplications+"@me"); err != nil {
		return nil, errors.New("couldn't fetch the Discord application, check DISCORDDOTBRIDGE_BOT_TOKEN")
	}

	var owner discord.UserID
	if app.Team != nil {
		owner = app.Team.OwnerID
	} else if app.Owner != nil {
		owner = app.Owner.ID
	}
	if !app.ID.IsValid() || !owner.IsValid() {
		return nil, errors.New("Discord didn't return an application owner")
	}
	bot := &discordBot{
		discordIdentity: discordIdentity{App: app.ID, Owner: owner},
		client:          conn.Client,
	}
	if err := transaction(func(s *state) error {
		if s.Discord != nil && *s.Discord != bot.discordIdentity {
			return errors.New("Discord application or owner changed, use a separate DISCORDDOTBRIDGE_DIR")
		}
		s.Discord = &bot.discordIdentity
		return nil
	}); err != nil {
		return nil, err
	}

	if err := bot.registerCommand(ctx); err != nil {
		return nil, err
	}
	log.Printf("Install DiscordDotBridge on your account at https://discord.com/oauth2/authorize?client_id=%s&scope=applications.commands&integration_type=%d",
		bot.App, userInstall)

	conn.AddHandler(bot.onInteraction)
	messages := make(chan *gateway.MessageCreateEvent, 32)
	conn.AddSyncHandler(func(e *gateway.MessageCreateEvent) {
		if e.GuildID.IsValid() || !bot.isOwner(&e.Author) || e.WebhookID.IsValid() ||
			e.ApplicationID.IsValid() || !e.ID.IsValid() ||
			(len(e.Attachments) == 0 && strings.TrimSpace(e.Content) == "") {
			return
		}
		if e.Type == discord.DefaultMessage || e.Type == discord.InlinedReplyMessage {
			messages <- e
		}
	})
	go func() {
		for e := range messages {
			bot.onMessage(e)
		}
	}()
	conn.AddHandler(func(*gateway.ReadyEvent) {
		log.Print("Discord gateway connected")
	})
	go func() {
		conn.Connect(context.Background())
		log.Fatal("Discord gateway stopped")
	}()
	go bot.deliverReplies()
	return bot, nil
}

func (b *discordBot) ownerDM(ctx context.Context) (discord.ChannelID, error) {
	b.dmLock.Lock()
	defer b.dmLock.Unlock()
	if b.dm.IsValid() {
		return b.dm, nil
	}

	channel, err := b.client.WithContext(ctx).CreatePrivateChannel(b.Owner)
	if err != nil {
		return 0, err
	}
	if channel.Type != discord.DirectMessage || !channel.ID.IsValid() ||
		len(channel.DMRecipients) != 1 || channel.DMRecipients[0].ID != b.Owner {
		return 0, errors.New("unexpected Discord DM recipient")
	}
	b.dm = channel.ID
	return b.dm, nil
}

func (b *discordBot) isOwner(user *discord.User) bool {
	return user != nil && user.ID == b.Owner && !user.Bot && !user.DiscordSystem
}

func (b *discordBot) onMessage(e *gateway.MessageCreateEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	channel, err := b.ownerDM(ctx)
	if err != nil {
		log.Print("couldn't verify the owner's DM channel")
		return
	}
	if e.ChannelID != channel {
		return
	}

	m := message{ID: e.ID.String(), Text: e.Content}
	var attachments []attachment
	for _, file := range e.Attachments {
		attachments = append(attachments, attachment{
			ID:          file.ID,
			Filename:    file.Filename,
			ContentType: file.ContentType,
			Size:        file.Size,
		})
	}

	if err := enqueue(m, true, nil, attachments...); err != nil {
		log.Print("couldn't queue the Discord message")
		if err := b.sendDM(ctx, "error-"+m.ID, 0, "I couldn't forward that message. Check the DiscordDotBridge subscription."); err != nil {
			log.Print("couldn't notify the owner about the failed message")
		}
	}
}
