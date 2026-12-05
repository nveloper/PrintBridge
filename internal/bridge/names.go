package bridge

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// NameStore keeps the names printers are advertised under on this
// network, as set from the web page. They are kept apart from the print
// server's own names and survive restarts (state_dir/names.json).
type NameStore struct {
	path string

	mu    sync.Mutex
	names map[string]map[string]string // upstream URL -> queue path -> name
	subs  []chan struct{}
}

// OpenNameStore loads dir/names.json; a missing file is an empty store.
func OpenNameStore(dir string) (*NameStore, error) {
	s := &NameStore{path: filepath.Join(dir, "names.json"), names: map[string]map[string]string{}}
	b, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.names); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	return s, nil
}

// checkName validates an advertised name: DNS-SD instance names are at
// most 63 bytes.
func checkName(n string) (string, error) {
	n = strings.TrimSpace(n)
	if len(n) > 63 {
		return "", fmt.Errorf("name is %d bytes; at most 63 are allowed", len(n))
	}
	if strings.ContainsAny(n, "\x00\r\n") {
		return "", fmt.Errorf("name contains control characters")
	}
	return n, nil
}

func (s *NameStore) get(upstream, queue string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.names[upstream][queue]
}

// Set stores name for the queue; an empty name removes it.
func (s *NameStore) Set(upstream, queue, name string) error {
	s.mu.Lock()
	m := s.names[upstream]
	if m == nil {
		m = map[string]string{}
		s.names[upstream] = m
	}
	if name == "" {
		delete(m, queue)
	} else {
		m[queue] = name
	}
	if len(m) == 0 {
		delete(s.names, upstream)
	}
	b, _ := json.MarshalIndent(s.names, "", "  ")
	subs := s.subs
	s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	for _, c := range subs {
		select {
		case c <- struct{}{}:
		default: // a wake-up is already pending
		}
	}
	return nil
}

// Changed returns a channel that receives after every Set.
func (s *NameStore) Changed() <-chan struct{} {
	c := make(chan struct{}, 1)
	if s == nil {
		return c
	}
	s.mu.Lock()
	s.subs = append(s.subs, c)
	s.mu.Unlock()
	return c
}
