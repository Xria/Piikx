package lan

import (
	"net"
	"strings"
	"testing"
)

func TestSelectUsesOneAddressOrAnExplicitActiveAddress(t *testing.T) {
	if selected, err := Select([]string{"192.168.1.4"}, ""); err != nil || selected != "192.168.1.4" {
		t.Fatalf("single selection = %q, %v", selected, err)
	}
	if selected, err := Select([]string{"10.0.0.2", "192.168.1.4"}, "192.168.1.4"); err != nil || selected != "192.168.1.4" {
		t.Fatalf("explicit selection = %q, %v", selected, err)
	}
	if selected, err := Select([]string{"192.168.1.4", "198.18.0.1"}, ""); err != nil || selected != "192.168.1.4" {
		t.Fatalf("private LAN selection = %q, %v", selected, err)
	}
	if _, err := Select([]string{"10.0.0.2", "192.168.1.4"}, ""); err == nil ||
		!strings.Contains(err.Error(), "--local --lan-address <address>") {
		t.Fatalf("ambiguous selection must explain the actual CLI option: %v", err)
	}
	if _, err := Select([]string{"10.0.0.2"}, "192.168.1.4"); err == nil {
		t.Fatal("inactive selection was accepted")
	}
}

func TestSelectReportsNoAvailableAddress(t *testing.T) {
	selected, err := Select(nil, "")
	if selected != "" || err == nil || err.Error() != "no active LAN IPv4 address is available" {
		t.Fatalf("empty selection must explain the missing LAN address: %q, %v", selected, err)
	}
}

func TestUsableIPv6Address(t *testing.T) {
	tests := []struct {
		address string
		usable  bool
	}{
		{"::1", false},
		{"::", false},
		{"fe80::1", false},
		{"ff02::1", false},
		{"::ffff:192.0.2.5", false},
		{"192.0.2.1", false},
		{"240e:b8f::1", true},
		{"fd00::1", true},
	}
	for _, test := range tests {
		ip := net.ParseIP(test.address)
		if ip == nil {
			t.Fatalf("parse test address %q", test.address)
		}
		if usable := isUsableIPv6(ip); usable != test.usable {
			t.Errorf("isUsableIPv6(%q) = %v, want %v", test.address, usable, test.usable)
		}
	}
}

func TestInterfaceIPv6PicksDeterministicAddress(t *testing.T) {
	addresses := []Address{
		{Address: "240e:b8f::1", Name: "ethernet"},
		{Address: "240e:b8f::2", Name: "ethernet"},
		{Address: "fd00::1", Name: "wifi"},
	}
	for _, test := range []struct {
		name      string
		address   string
		wantError bool
	}{
		{"ethernet", "240e:b8f::1", false},
		{"wifi", "fd00::1", false},
		{"mobile", "", true},
	} {
		selected, err := InterfaceIPv6(addresses, test.name)
		if test.wantError {
			if selected != "" || err == nil || err.Error() != "selected P2P interface has no active IPv6 address" {
				t.Errorf("missing interface %q = %q, %v", test.name, selected, err)
			}
			continue
		}
		if err != nil || selected != test.address {
			t.Errorf("interface %q = %q, %v; want %q", test.name, selected, err, test.address)
		}
	}
}

func TestListIPv6ReturnsSortedUniqueUsableAddresses(t *testing.T) {
	addresses, err := ListIPv6()
	if err != nil {
		t.Fatalf("ListIPv6() error = %v", err)
	}
	for index, address := range addresses {
		ip := net.ParseIP(address.Address)
		if ip == nil || !isUsableIPv6(ip) {
			t.Fatalf("ListIPv6() returned unusable address %+v", address)
		}
		if address.Name == "" {
			t.Fatalf("ListIPv6() returned address without interface name: %+v", address)
		}
		if index > 0 && addresses[index-1].Address >= address.Address {
			t.Fatalf("ListIPv6() addresses are not sorted and unique: %q then %q", addresses[index-1].Address, address.Address)
		}
	}
	if len(addresses) == 0 {
		return
	}
	name := addresses[0].Name
	if selected, err := InterfaceIPv6(addresses, name); err != nil || selected != addresses[0].Address {
		t.Fatalf("InterfaceIPv6(%q) = %q, %v; want %q", name, selected, err, addresses[0].Address)
	}
}
