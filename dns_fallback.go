package main

import (
	"bufio"
	"context"
	"net"
	"os"
	"runtime"
	"strings"
	"time"
)

// Android (e.g. Termux on a phone) has no /etc/resolv.conf, so Go's built-in
// resolver would ask 127.0.0.1:53 and every lookup (Firebase, Cloudflare TURN)
// would fail. When that file is missing, send DNS queries to DNS_SERVER, the
// first nameserver in Termux's resolv.conf, or 1.1.1.1, in that order.
func init() {
	if runtime.GOOS == "windows" {
		return
	}
	if _, err := os.Stat("/etc/resolv.conf"); err == nil {
		return
	}
	server := fallbackNameserver(os.Getenv("DNS_SERVER"), os.Getenv("PREFIX"))
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, server)
		},
	}
}

// fallbackNameserver picks host:port for DNS when /etc/resolv.conf is missing.
func fallbackNameserver(envServer, termuxPrefix string) string {
	if envServer != "" {
		return withDNSPort(envServer)
	}
	if termuxPrefix != "" {
		if f, err := os.Open(termuxPrefix + "/etc/resolv.conf"); err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				fields := strings.Fields(sc.Text())
				if len(fields) >= 2 && fields[0] == "nameserver" {
					return withDNSPort(fields[1])
				}
			}
		}
	}
	return "1.1.1.1:53"
}

func withDNSPort(host string) string {
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	return net.JoinHostPort(host, "53")
}
