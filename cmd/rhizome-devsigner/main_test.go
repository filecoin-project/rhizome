package main

import "testing"

func TestListenAddress(t *testing.T) {
	for _, tc := range []struct {
		name, addr, want string
	}{
		{"default", "", "127.0.0.1:9091"},
		{"IPv4 loopback", "127.0.0.1:9100", "127.0.0.1:9100"},
		{"IPv6 loopback", "[::1]:9100", "[::1]:9100"},
		{"implicit wildcard", ":9100", ""},
		{"IPv4 wildcard", "0.0.0.0:9100", ""},
		{"IPv6 wildcard", "[::]:9100", ""},
		{"non-loopback IP", "192.0.2.1:9100", ""},
		{"hostname", "localhost:9100", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := listenAddress(tc.addr)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted unsafe listen address %q", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("listenAddress(%q) = %q, %v; want %q, nil", tc.addr, got, err, tc.want)
			}
		})
	}
}
