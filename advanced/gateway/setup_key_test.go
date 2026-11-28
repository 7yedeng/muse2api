package main

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestSetupKeyRequiresSameOriginPOSTAndCSRF(t *testing.T) {
	g, _ := fixture(t, false)
	form := url.Values{"csrf": {g.csrf}}
	if request(g, "GET", "/setup/key", "", false).Code != 405 {
		t.Fatal("API key route accepted GET")
	}
	if setupPost(g, "/setup/key", url.Values{}, "http://"+listenAddress).Code != 403 {
		t.Fatal("API key route accepted missing CSRF")
	}
	for _, origin := range []string{"https://other.example", ""} {
		if setupPost(g, "/setup/key", form, origin).Code != 403 {
			t.Fatal("API key route accepted a non-setup origin")
		}
	}
	res := setupPost(g, "/setup/key", form, "http://"+listenAddress)
	var value map[string]string
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &value) != nil || len(value) != 1 || value["api_key"] != testKey {
		t.Fatal("authorized local key copy did not return only the configured key")
	}
	if res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("API key response became cacheable or CORS-readable")
	}
}

func TestSetupKeyIsAbsentFromHealthStatusPageAndModels(t *testing.T) {
	g, _ := fixture(t, false)
	for _, path := range []string{"/health", "/setup/status", "/setup", "/v1/models"} {
		res := request(g, "GET", path, "", true)
		if strings.Contains(res.Body.String(), testKey) {
			t.Fatal("API key appeared outside the authorized copy route")
		}
	}
	page := request(g, "GET", "/setup", "", false).Body.String()
	if !strings.Contains(page, "复制 API Key") || !strings.Contains(page, "session_saved=true") || strings.Contains(page, "关闭服务后失效") {
		t.Fatal("setup page lost key-copy control or misstated encrypted session persistence")
	}
}
