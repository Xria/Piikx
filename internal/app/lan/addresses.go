package lan

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/wlynxg/anet"
)

type Address struct {
	Address string `json:"address"`
	Name    string `json:"name"`
}

// List returns active non-loopback IPv4 addresses with their interface names.
func List() ([]Address, error) {
	interfaces, err := anet.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list network interfaces: %w", err)
	}
	unique := make(map[string]Address)
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 || networkInterface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, addressErr := anet.InterfaceAddrsByInterface(&networkInterface)
		if addressErr != nil {
			continue
		}
		for _, address := range addresses {
			ip, _, parseErr := net.ParseCIDR(address.String())
			if parseErr != nil || ip.To4() == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			value := ip.String()
			if previous, exists := unique[value]; !exists || networkInterface.Name < previous.Name {
				unique[value] = Address{Address: value, Name: networkInterface.Name}
			}
		}
	}
	result := make([]Address, 0, len(unique))
	for _, address := range unique {
		result = append(result, address)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Address < result[right].Address })
	if len(result) == 0 {
		return nil, errors.New("no active LAN IPv4 address is available")
	}
	return result, nil
}

// InterfaceIPv4 uses the same deterministic address order as the launcher.
func InterfaceIPv4(addresses []Address, name string) (string, error) {
	for _, address := range addresses {
		if address.Name == name {
			return address.Address, nil
		}
	}
	return "", errors.New("selected P2P interface has no active IPv4 address")
}

// ListIPv6 returns active non-loopback global or unique-local IPv6 addresses with their interface names.
func ListIPv6() ([]Address, error) {
	interfaces, err := anet.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("list network interfaces: %w", err)
	}
	unique := make(map[string]Address)
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 || networkInterface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, addressErr := anet.InterfaceAddrsByInterface(&networkInterface)
		if addressErr != nil {
			continue
		}
		for _, address := range addresses {
			ip, _, parseErr := net.ParseCIDR(address.String())
			if parseErr != nil || !isUsableIPv6(ip) {
				continue
			}
			value := ip.String()
			if previous, exists := unique[value]; !exists || networkInterface.Name < previous.Name {
				unique[value] = Address{Address: value, Name: networkInterface.Name}
			}
		}
	}
	result := make([]Address, 0, len(unique))
	for _, address := range unique {
		result = append(result, address)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Address < result[right].Address })
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

// InterfaceIPv6 uses the deterministic address order of ListIPv6.
func InterfaceIPv6(addresses []Address, name string) (string, error) {
	for _, address := range addresses {
		if address.Name == name {
			return address.Address, nil
		}
	}
	return "", errors.New("selected P2P interface has no active IPv6 address")
}

// isUsableIPv6 reports whether ip is a global or unique-local IPv6 unicast address
// that can be offered as a P2P host candidate.
func isUsableIPv6(ip net.IP) bool {
	if ip == nil || ip.To4() != nil || ip.IsLoopback() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsMulticast() {
		return false
	}
	return ip.IsGlobalUnicast()
}

func Addresses() ([]string, error) {
	addresses, err := List()
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(addresses))
	for _, address := range addresses {
		result = append(result, address.Address)
	}
	return result, nil
}

func Select(addresses []string, preferred string) (string, error) {
	preferred = strings.TrimSpace(preferred)
	if preferred != "" {
		for _, address := range addresses {
			if address == preferred {
				return preferred, nil
			}
		}
		return "", errors.New("selected LAN address is not active")
	}
	if len(addresses) == 0 {
		return "", errors.New("no active LAN IPv4 address is available")
	}
	if len(addresses) == 1 {
		return addresses[0], nil
	}
	private := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if ip := net.ParseIP(address); ip != nil && ip.IsPrivate() {
			private = append(private, address)
		}
	}
	if len(private) == 1 {
		return private[0], nil
	}
	return "", fmt.Errorf("multiple LAN addresses are active; restart with --local --lan-address <address>, choosing from: %s; public-link mode does not require this selection", strings.Join(addresses, ", "))
}
