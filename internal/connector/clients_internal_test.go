package connector

import "testing"

// The client metadata fetch never connects inside: loopback, private, link-local,
// CGNAT/Tailscale (100.64.0.0/10), multicast, unspecified, IPv4 and IPv6.
func TestFetchRefusesInternalAddresses(t *testing.T) {
	for _, addr := range []string{
		"127.0.0.1:443", "[::1]:443", "10.0.0.5:443", "172.16.0.1:443", "192.168.1.1:443",
		"169.254.169.254:80", "[fe80::1]:443", "100.64.0.1:443", "100.74.11.69:443", "100.127.255.255:443",
		"0.0.0.0:443", "[::]:443", "224.0.0.1:443", "[fc00::1]:443", "not-an-ip:443",
	} {
		if err := refuseInternalAddress(addr); err == nil {
			t.Errorf("%s was allowed", addr)
		}
	}
	for _, addr := range []string{"160.79.104.10:443", "104.18.32.47:443", "100.128.0.1:443", "[2606:4700::6810:1]:443"} {
		if err := refuseInternalAddress(addr); err != nil {
			t.Errorf("%s was refused: %v", addr, err)
		}
	}
}
