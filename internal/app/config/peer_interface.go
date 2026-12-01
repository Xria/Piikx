package config

import (
	"encoding/json"
	"errors"
	"os"
	"sync"
)

// PeerInterfacePreference is local to the App. Store the interface name so a
// fresh connection can use its current IPv4 address after a DHCP change.
type PeerInterfacePreference struct {
	mu   sync.Mutex
	path string
	name string
}

func LoadPeerInterface(configPath string) (*PeerInterfacePreference, error) {
	p := &PeerInterfacePreference{path: configPath + ".peer-interface"}
	data, err := os.ReadFile(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p.name); err != nil {
		return p, err
	}
	return p, nil
}

func (p *PeerInterfacePreference) Name() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.name
}

func (p *PeerInterfacePreference) Save(name string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	data, err := json.Marshal(name)
	if err != nil {
		return err
	}
	if err := saveFile(p.path, append(data, '\n')); err != nil {
		return err
	}
	p.name = name
	return nil
}
