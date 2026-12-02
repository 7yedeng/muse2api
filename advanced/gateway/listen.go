package main

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strconv"
)

// Each process/slot selects a numeric loopback address before serving. Data and
// encrypted session storage remain relative to that process's working directory.
func (g *gateway) configureListenAddress(raw string) error {
	if raw == "" {
		raw = listenAddress
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || port == "" {
		return errors.New("listen address requires a numeric loopback IP and explicit port")
	}
	address, err := netip.ParseAddr(host)
	if err != nil || address.Zone() != "" || !address.IsLoopback() {
		return errors.New("listen address must be a numeric loopback IP")
	}
	for _, digit := range port {
		if digit < '0' || digit > '9' {
			return errors.New("listen port must be numeric")
		}
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return errors.New("listen port is outside the valid range")
	}
	g.listenHost = net.JoinHostPort(address.String(), strconv.Itoa(portNumber))
	return nil
}

func (g *gateway) localRequest(r *http.Request) bool {
	configured := g.listenHost
	if configured == "" {
		configured = listenAddress
	}
	_, port, err := net.SplitHostPort(configured)
	if err != nil || r.Host != configured && r.Host != net.JoinHostPort("localhost", port) {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	address, err := netip.ParseAddr(host)
	return err == nil && address.Zone() == "" && address.IsLoopback()
}
