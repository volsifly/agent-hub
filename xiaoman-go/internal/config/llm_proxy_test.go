package config

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestBuildLLMProxyURL(t *testing.T) {
	u, err := BuildLLMProxyURL(false, "http", "127.0.0.1", 7890, "", "")
	if err != nil || u != nil {
		t.Fatalf("disabled proxy expected (nil, nil), got (%v, %v)", u, err)
	}

	cases := []struct {
		name     string
		typ      string
		host     string
		port     int
		user     string
		pass     string
		want     string
		wantErr  bool
	}{
		{name: "http", typ: "http", host: "127.0.0.1", port: 7890, want: "http://127.0.0.1:7890"},
		{name: "https", typ: "HTTPS", host: "proxy.example.com", port: 8443, want: "https://proxy.example.com:8443"},
		{name: "socks5_auth", typ: "socks5", host: "10.0.0.2", port: 1080, user: "alice", pass: "s3cr3t", want: "socks5://alice:s3cr3t@10.0.0.2:1080"},
		{name: "strip_prefix", typ: "http", host: "http://127.0.0.1/", port: 8080, want: "http://127.0.0.1:8080"},
		{name: "invalid_type", typ: "ftp", host: "127.0.0.1", port: 7890, wantErr: true},
		{name: "empty_host", typ: "http", host: "", port: 7890, wantErr: true},
		{name: "invalid_port", typ: "socks5", host: "127.0.0.1", port: 0, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildLLMProxyURL(true, tc.typ, tc.host, tc.port, tc.user, tc.pass)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (url=%v)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.String() != tc.want {
				t.Fatalf("got %q, want %q", got.String(), tc.want)
			}
		})
	}
}

func TestNewLLMHTTPClientUsesHTTPProxy(t *testing.T) {
	proxied := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-proxy"))
	}))
	defer proxySrv.Close()

	pu, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var port int
	_, _ = url.Parse(proxySrv.URL)
	if p := pu.Port(); p != "" {
		for _, ch := range p {
			port = port*10 + int(ch-'0')
		}
	}

	cfg := &Config{
		LLMProxyEnabled: true,
		LLMProxyType:    "http",
		LLMProxyHost:    pu.Hostname(),
		LLMProxyPort:    port,
	}
	client, err := cfg.NewLLMHTTPClient(3 * time.Second)
	if err != nil {
		t.Fatalf("NewLLMHTTPClient error: %v", err)
	}
	resp, err := client.Get("http://example.invalid/v1/models")
	if err != nil {
		t.Fatalf("GET via proxy error: %v", err)
	}
	resp.Body.Close()
	if !proxied {
		t.Fatalf("expected request to go through proxy server")
	}
}
