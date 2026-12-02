package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

type slotConfig struct {
	ID       string `json:"id"`
	URL      string `json:"url"`
	KeyEnv   string `json:"key_env"`
	Disabled bool   `json:"disabled,omitempty"`
}
type config struct {
	Listen            string       `json:"listen"`
	KeyEnv            string       `json:"key_env"`
	TrustRelayOwner   bool         `json:"trust_relay_owner"`
	StateFile         string       `json:"state_file"`
	LegacyDefaultSlot string       `json:"legacy_default_slot,omitempty"`
	Slots             []slotConfig `json:"slots"`
}

var configError = errors.New("invalid private router configuration")
var tokenPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var slotPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var ownerPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var resourcePattern = regexp.MustCompile(`^(?:mcv-|mtu-|file-|video-)[A-Za-z0-9_-]{1,160}$`)

type slot struct {
	id           string
	base         *url.URL
	key          string
	disabled     bool
	blockedUntil time.Time
}

func readConfig(path string) (config, error) {
	var c config
	raw, err := privateRead(path, 1<<20)
	if err != nil {
		return c, configError
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.Decode(&struct{}{}) != io.EOF {
		return c, configError
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:18690"
	}
	return c, nil
}
func makeSlots(c config) ([]*slot, map[string]string, string, error) {
	if !c.TrustRelayOwner || !tokenPattern.MatchString(c.KeyEnv) || len(os.Getenv(c.KeyEnv)) < 24 || c.StateFile == "" || len(c.Slots) == 0 || len(c.Slots) > 32 {
		return nil, nil, "", configError
	}
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return nil, nil, "", configError
	}
	registry := map[string]string{}
	addresses := map[string]bool{}
	var slots []*slot
	for _, sc := range c.Slots {
		u, err := url.Parse(sc.URL)
		if err != nil || !slotPattern.MatchString(sc.ID) || registry[sc.ID] != "" || !tokenPattern.MatchString(sc.KeyEnv) || len(os.Getenv(sc.KeyEnv)) < 24 || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") {
			return nil, nil, "", configError
		}
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "https" && !(u.Scheme == "http" && ip != nil && ip.IsLoopback()) {
			return nil, nil, "", configError
		}
		if strings.ContainsAny(u.Host, "\\\r\n") {
			return nil, nil, "", configError
		}
		u.Path = ""
		if addresses[u.String()] {
			return nil, nil, "", configError
		}
		addresses[u.String()] = true
		registry[sc.ID] = u.String()
		slots = append(slots, &slot{id: sc.ID, base: u, key: os.Getenv(sc.KeyEnv), disabled: sc.Disabled})
	}
	if c.LegacyDefaultSlot != "" && registry[c.LegacyDefaultSlot] == "" {
		return nil, nil, "", configError
	}
	return slots, registry, os.Getenv(c.KeyEnv), nil
}
func secureClient() *http.Client {
	return secureClientWithHeaderTimeout(13 * time.Minute)
}

// Keep synchronous media/chat's legitimate twelve-minute processing window
// below the router's twenty-minute total deadline. Health probes supply their
// own much shorter request context, independent of this business timeout.
func secureClientWithHeaderTimeout(timeout time.Duration) *http.Client {
	// Fresh HTTP/1 connections deliberately avoid net/http's transparent retry
	// on reused connections, including bodyless POSTs with idempotency headers.
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, DialContext: (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ResponseHeaderTimeout: timeout, IdleConnTimeout: 90 * time.Second, MaxIdleConns: 64, MaxIdleConnsPerHost: 4}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
