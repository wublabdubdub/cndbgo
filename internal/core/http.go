package core

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const HTTPRetries = 5

type httpStatusError struct {
	code       int
	retryAfter string
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("分发站返回 HTTP %d", e.code) }

func responseError(response *http.Response) error {
	_ = response.Body.Close()
	return &httpStatusError{response.StatusCode, response.Header.Get("Retry-After")}
}

func httpScheme(scheme string) bool { return scheme == "http" || scheme == "https" }

func newHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	result := *client
	result.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !httpScheme(req.URL.Scheme) || (via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https") {
			return Error("拒绝介质下载重定向到不安全的协议")
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(req, via)
		}
		if len(via) >= 10 {
			return Error("分发站重定向次数过多")
		}
		return nil
	}
	return &result
}

func newDownloadTransport(workers int) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Parallel ranges need independent TCP connections on high-latency links.
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	transport.MaxIdleConns = max(64, workers*2)
	transport.MaxIdleConnsPerHost = max(32, workers)
	transport.MaxConnsPerHost = 0
	transport.ReadBufferSize = 64 * 1024
	transport.DisableCompression = true
	return transport
}

func request(ctx context.Context, client *http.Client, method, locator, byteRange string, noCache bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, locator, nil)
	if err != nil || !httpScheme(req.URL.Scheme) || req.URL.Hostname() == "" {
		return nil, Error("介质地址必须使用 HTTP 或 HTTPS")
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	if noCache {
		req.Header.Set("Cache-Control", "no-cache, no-store")
		req.Header.Set("Pragma", "no-cache")
	}
	return client.Do(req)
}

func retryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var reported Error
	var tlsCert *tls.CertificateVerificationError
	var badCert x509.UnknownAuthorityError
	var invalidCert x509.CertificateInvalidError
	var wrongHost x509.HostnameError
	if errors.As(err, &reported) || errors.As(err, &tlsCert) ||
		errors.As(err, &badCert) || errors.As(err, &invalidCert) || errors.As(err, &wrongHost) {
		return false
	}
	var status *httpStatusError
	if errors.As(err, &status) {
		switch status.code {
		case 408, 429, 500, 502, 503, 504, 520, 521, 522, 523, 524, 525:
			return true
		default:
			return false
		}
	}
	var network net.Error
	var requestError *url.Error
	return errors.As(err, &network) || errors.As(err, &requestError) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.DeadlineExceeded)
}

func retryDelay(err error, attempt int) time.Duration {
	delay := time.Duration(1<<min(attempt, 3)) * time.Second
	var status *httpStatusError
	if errors.As(err, &status) && (status.code == 429 || status.code == 503) {
		delay = max(delay, 5*time.Second)
		if seconds, err := strconv.ParseUint(strings.TrimSpace(status.retryAfter), 10, 32); err == nil {
			delay = max(delay, time.Duration(min(seconds, 60))*time.Second)
		}
	}
	return delay
}

func waitRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
