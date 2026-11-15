package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestProbeCandidates 探测候选地址：显式 --base-url 原样唯一；配置监听地址的
// 通配/回环写法归一化为 127.0.0.1；具体地址保留并追加 127.0.0.1 兜底（去重）。
func TestProbeCandidates(t *testing.T) {
	cases := []struct {
		baseURL, host string
		port          int
		want          []string
	}{
		{"", "192.168.27.4", 8058, []string{"http://192.168.27.4:8058", "http://127.0.0.1:8058"}},
		{"", "0.0.0.0", 8058, []string{"http://127.0.0.1:8058"}},
		{"", "", 8058, []string{"http://127.0.0.1:8058"}},
		{"", "localhost", 8058, []string{"http://127.0.0.1:8058"}},
		{"", "127.0.0.1", 8058, []string{"http://127.0.0.1:8058"}},
		{"", "::1", 8058, []string{"http://127.0.0.1:8058"}},
		{"http://10.0.0.9:9999", "192.168.27.4", 8058, []string{"http://10.0.0.9:9999"}},
	}
	for _, c := range cases {
		got := probeCandidates(c.baseURL, c.host, c.port)
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("probeCandidates(%q,%q,%d) = %v，期望 %v", c.baseURL, c.host, c.port, got, c.want)
		}
	}
}

// newClosedAddr 返回一个确定无监听的 127.0.0.1 地址，用于稳定构造连接失败。
func newClosedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + addr
}

// TestProbeAnyAnySuccess 任一候选返回 2xx/3xx 即视为自检成功，其余候选失败不影响。
func TestProbeAnyAnySuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	ok, info := probeAny(client, []string{newClosedAddr(t), srv.URL})
	if !ok {
		t.Fatalf("任一候选成功应返回 true，info=%s", info)
	}
	if !strings.Contains(info, srv.URL) || !strings.Contains(info, "HTTP 200") {
		t.Fatalf("成功 info 应含命中候选与状态码，实际 %s", info)
	}
}

// TestProbeAnyAllFail 全部候选失败才报 fail，且失败原因包含每个候选地址。
func TestProbeAnyAllFail(t *testing.T) {
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	bases := []string{newClosedAddr(t), newClosedAddr(t)}
	ok, info := probeAny(client, bases)
	if ok {
		t.Fatalf("全部候选失败应返回 false，info=%s", info)
	}
	for _, base := range bases {
		if !strings.Contains(info, base) {
			t.Fatalf("失败 info 应包含候选 %s 的原因，实际 %s", base, info)
		}
	}
	if !strings.Contains(info, "connection refused") {
		t.Fatalf("失败 info 应包含 connection refused 原因，实际 %s", info)
	}
}
