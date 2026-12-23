package src

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func validHTTPS(raw string, u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		(u.Port() == "" || u.Port() == "443") && !strings.HasSuffix(u.Host, ":") &&
		!strings.ContainsAny(raw, "#\\ \r\n\t")
}

func validCallback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !validHTTPS(raw, u) {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "chatgpt.com" || strings.HasSuffix(host, ".chatgpt.com") ||
		host == "openai.com" || strings.HasSuffix(host, ".openai.com")
}

var specialAddresses = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicIP(addr netip.Addr) bool {
	ip := addr.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	for _, prefix := range specialAddresses {
		if prefix.Contains(ip) {
			return false
		}
	}
	return ip.Is4() || netip.MustParsePrefix("2000::/3").Contains(ip)
}

func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	for _, ip := range addresses {
		if !publicIP(ip) {
			return nil, errors.New("non-public address")
		}
	}

	// Only the TCP dial uses the literal IP. TLS still verifies the original hostname.
	dialer := net.Dialer{Timeout: 4 * time.Second}
	for _, ip := range addresses {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("no reachable address")
}

var publicHTTP = http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		DialContext:            dialPublic,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		TLSHandshakeTimeout:    5 * time.Second,
		MaxResponseHeaderBytes: 16 << 10,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func signature(key []byte, id, stamp string, body []byte) string {
	mac := hmac.New(sha256.New, key)
	io.WriteString(mac, id+"."+stamp+".")
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (sub subscription) post(ctx context.Context, id string, body []byte) (*http.Response, string) {
	if !validCallback(sub.URL) || len(body) > 256<<10 {
		return nil, "challenge_failed"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.URL, bytes.NewReader(body))
	if err != nil {
		return nil, "challenge_failed"
	}
	now := time.Now()
	stamp := strconv.FormatInt(now.Unix(), 10)
	sig := signature(sub.Key, id, stamp, body)
	if now.Before(sub.RotateUntil) {
		sig += " " + signature(sub.PreviousKey, id, stamp, body)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Webhook-Id", id)
	req.Header.Set("Webhook-Timestamp", stamp)
	req.Header.Set("Webhook-Signature", sig)
	req.Header.Set("X-MCP-Subscription-Id", sub.ID)

	resp, err := publicHTTP.Do(req)
	if err == nil {
		return resp, ""
	}
	var networkError net.Error
	var certError *tls.CertificateVerificationError
	switch {
	case errors.As(err, &networkError) && networkError.Timeout():
		return nil, "timeout"
	case errors.As(err, &certError):
		return nil, "tls_error"
	default:
		return nil, "connection_refused"
	}
}

func (sub subscription) verify(ctx context.Context) string {
	challenge := rand.Text()
	body, _ := json.Marshal(object{"type": "verification", "challenge": challenge})
	resp, reason := sub.post(ctx, "msg_verification_"+rand.Text(), body)
	if resp == nil {
		return reason
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return "http_5xx"
	}
	if resp.StatusCode >= 400 {
		return "http_4xx"
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "challenge_failed"
	}
	var echo struct{ Challenge string }
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &echo) != nil ||
		subtle.ConstantTimeCompare([]byte(echo.Challenge), []byte(challenge)) != 1 {
		return "challenge_failed"
	}
	return ""
}
