//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
)

// History distinguishes a retired free model from a typo. It never authorizes
// a request by itself and contains no prompts, credentials or session data.
type privacy struct {
	Training bool `json:"training"`
	ZDR      bool `json:"zdr"`
}

var validModelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func (c *catalog) loadHistory(path string) error {
	c.historyFile = path
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var saved map[string]privacy
	if json.Unmarshal(raw, &saved) != nil || saved == nil {
		return errors.New("invalid model history")
	}
	for id := range saved {
		if !validModelID.MatchString(id) {
			return errors.New("invalid historical model ID")
		}
	}
	c.known = saved
	return nil
}

// Called under the catalog lock after a successful authenticated refresh.
// Write only changes, then atomically replace the previous file.
func (c *catalog) remember(models map[string]model) error {
	if c.known == nil {
		c.known = make(map[string]privacy)
	}

	for id, m := range models {
		if !validModelID.MatchString(id) {
			continue
		}
		entry := privacy{Training: m.Training, ZDR: m.ZDR}
		if prior, ok := c.known[id]; !ok || prior != entry {
			c.historyDirty = true
			c.known[id] = entry
		}
	}
	if c.historyFile == "" || !c.historyDirty {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(c.historyFile), ".history-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c.known)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), c.historyFile); err != nil {
		return err
	}
	c.historyDirty = false
	return nil
}
