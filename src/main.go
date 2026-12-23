package src

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

func serve(origin string) error {
	origin = strings.TrimSuffix(origin, "/")
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || origin != "https://"+u.Host {
		return errors.New("pass an HTTPS origin without a path, query or trailing slash")
	}
	file, err := lock("server.lock", syscall.LOCK_NB)
	if err != nil {
		return err
	}
	defer file.Close()
	addr := os.Getenv("DISCORDDOTBRIDGE_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8787"
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	token := strings.TrimSpace(os.Getenv("DISCORDDOTBRIDGE_BOT_TOKEN"))
	err = transaction(func(s *state) error {
		if s.Discord != nil && token == "" {
			return errors.New("set DISCORDDOTBRIDGE_BOT_TOKEN to reconnect the Discord bot")
		}
		if s.Origin != "" && s.Origin != origin {
			return errors.New("origin changed, run ./discorddotbridge revoke before switching")
		}
		s.Origin = origin
		return nil
	})
	if err != nil {
		return err
	}
	bridge := server{origin: origin}
	if token != "" {
		bridge.bot, err = startDiscord(token)
		if err != nil {
			return err
		}
	}
	go deliverEvents()
	srv := http.Server{
		Handler:        bridge.routes(),
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   20 * time.Second,
		IdleTimeout:    60 * time.Second,
		MaxHeaderBytes: 32 << 10,
	}
	log.Printf("Listening on %s for %s/mcp", listener.Addr(), origin)
	return srv.Serve(listener)
}

func status(s *state) error {
	s.expire(time.Now())
	fmt.Printf("%d active subscription(s), %d recorded message(s)\n", len(s.Subscriptions), len(s.Replies))
	for _, sub := range s.Subscriptions {
		fmt.Printf("Verified subscription %s expires %s\n", sub.ID, sub.Expires.Format(time.RFC3339))
	}
	for _, e := range s.Events {
		for id, d := range e.Deliveries {
			fmt.Printf("%s -> %s: %s (%d attempts)\n", e.ID, id, d.Status, d.Attempts)
		}
	}
	for _, m := range s.Replies {
		fmt.Printf("%s send_message %s (%d bytes)", m.Received.Format(time.RFC3339), m.MessageID, len(m.Text))
		if m.Discord != nil {
			fmt.Printf(" Discord: %s", m.Discord.Status)
		}
		fmt.Println()
	}
	return nil
}

func run(args []string) error {
	if path := os.Getenv("DISCORDDOTBRIDGE_DIR"); path != "" {
		directory = path
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("use a private directory with mode 0700")
	}
	switch {
	case len(args) == 1 && args[0] == "serve":
		domain := strings.TrimSpace(os.Getenv("DISCORDDOTBRIDGE_DOMAIN"))
		if domain == "" {
			return errors.New("set DISCORDDOTBRIDGE_DOMAIN or pass an HTTPS origin to serve")
		}
		return serve("https://" + strings.TrimPrefix(domain, "https://"))
	case len(args) == 2 && args[0] == "serve":
		return serve(args[1])
	case len(args) == 1 && args[0] == "pair":
		return pair()
	case len(args) == 1 && args[0] == "status":
		return transaction(status)
	case len(args) == 2 && args[0] == "show":
		return transaction(func(s *state) error {
			m, ok := s.Replies[args[1]]
			if !ok {
				return errors.New("no recorded message for this ID")
			}
			fmt.Printf("%q\n", m.Text)
			return nil
		})
	case len(args) == 1 && args[0] == "revoke":
		return transaction(func(s *state) error {
			s.revoke()
			s.Origin = ""
			return nil
		})
	case (len(args) == 2 || len(args) == 3) && args[0] == "emit":
		id := rand.Text()
		if len(args) == 3 {
			id = args[2]
		}
		if err := enqueue(message{id, args[1]}, false, nil); err != nil {
			return err
		}
		fmt.Println("Message ID:", id)
		return nil
	default:
		return errors.New("usage: discorddotbridge serve [https://host] | pair | emit 'text' [id] | status | show id | revoke")
	}
}

func Main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}
