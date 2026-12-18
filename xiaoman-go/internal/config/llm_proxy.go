package config

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ValidLLMProxyTypes 支持的模型调用代理协议类型。
var ValidLLMProxyTypes = map[string]bool{
	"http":   true,
	"https":  true,
	"socks5": true,
}

// BuildLLMProxyURL 根据代理开关与参数构造标准代理 URL（支持 http / https / socks5）。
// 未开启时返回 (nil, nil)。
func BuildLLMProxyURL(enabled bool, proxyType, host string, port int, username, password string) (*url.URL, error) {
	if !enabled {
		return nil, nil
	}
	scheme := strings.ToLower(strings.TrimSpace(proxyType))
	if scheme == "" {
		scheme = "http"
	}
	if !ValidLLMProxyTypes[scheme] {
		return nil, fmt.Errorf("不支持的代理协议 %q（仅支持 http / https / socks5）", proxyType)
	}
	h := strings.TrimSpace(host)
	// 容错：若用户不小心带了协议头，自动剥离
	for _, prefix := range []string{"http://", "https://", "socks5://", "socks5h://"} {
		if strings.HasPrefix(strings.ToLower(h), prefix) {
			h = h[len(prefix):]
			break
		}
	}
	h = strings.TrimRight(h, "/")
	if h == "" {
		return nil, fmt.Errorf("已启用代理但未填写代理主机")
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("代理端口须在 1 ~ 65535 之间（当前 %d）", port)
	}
	u := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(h, strconv.Itoa(port)),
	}
	user := strings.TrimSpace(username)
	if user != "" || password != "" {
		u.User = url.UserPassword(user, password)
	}
	return u, nil
}

// LLMProxyURL 基于当前配置构造代理 URL。
func (c *Config) LLMProxyURL() (*url.URL, error) {
	if c == nil {
		return nil, nil
	}
	return BuildLLMProxyURL(
		c.LLMProxyEnabled,
		c.LLMProxyType,
		c.LLMProxyHost,
		c.LLMProxyPort,
		c.LLMProxyUsername,
		c.LLMProxyPassword,
	)
}

// NewLLMHTTPClient 构造用于模型调用的 http.Client（按当前配置决定是否走代理）。
func (c *Config) NewLLMHTTPClient(timeout time.Duration) (*http.Client, error) {
	if c == nil {
		return &http.Client{Timeout: timeout}, nil
	}
	return NewLLMHTTPClientWithProxy(
		timeout,
		c.LLMProxyEnabled,
		c.LLMProxyType,
		c.LLMProxyHost,
		c.LLMProxyPort,
		c.LLMProxyUsername,
		c.LLMProxyPassword,
	)
}

// NewLLMHTTPClientWithProxy 使用显式代理参数构造 http.Client（供模型调用与连通性测试共用）。
func NewLLMHTTPClientWithProxy(
	timeout time.Duration,
	enabled bool,
	proxyType, host string,
	port int,
	username, password string,
) (*http.Client, error) {
	proxyURL, err := BuildLLMProxyURL(enabled, proxyType, host, port, username, password)
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if proxyURL != nil {
		tr.Proxy = http.ProxyURL(proxyURL)
	} else {
		tr.Proxy = nil
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}, nil
}
