package src

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"
)

type state struct {
	Origin        string
	Discord       *discordIdentity `json:",omitempty"`
	Auth          authorization
	Subscriptions map[string]subscription
	Events        map[string]*event
	Replies       map[string]reply
}

type reply struct {
	MessageID string
	Text      string
	Received  time.Time
	Discord   *outgoing `json:",omitempty"`
}

var directory = ".discorddotbridge"

// Only use this snapshot to reject requests early. The CLI can revoke access
// at any time, so always verify credentials again under the state lock.
var lastAuth atomic.Pointer[authorization]

func lock(name string, flags int) (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(directory, name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|flags); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// The CLI and the server share one small snapshot. Never hold the lock during a webhook request.
func transaction(change func(*state) error) error {
	file, err := lock("state.lock", 0)
	if err != nil {
		return err
	}
	defer file.Close()

	path := filepath.Join(directory, "state.json")
	data, err := os.ReadFile(path)
	s := state{
		Subscriptions: make(map[string]subscription),
		Events:        make(map[string]*event),
		Replies:       make(map[string]reply),
	}
	if err == nil {
		if err := json.Unmarshal(data, &s); err != nil {
			return errors.New("can't read the bridge state")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := change(&s); err != nil {
		return err
	}
	next, err := json.Marshal(s)
	if err != nil {
		return err
	}
	auth := s.Auth
	if bytes.Equal(next, data) {
		lastAuth.Store(&auth)
		return nil
	}
	tmp, err := os.CreateTemp(directory, "state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(next); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	lastAuth.Store(&auth)
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
