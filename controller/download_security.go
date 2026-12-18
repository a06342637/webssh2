package controller

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"webssh/core"
)

const (
	defaultRemoteDownloadMaxBytes = int64(1 << 30)
	hardRemoteDownloadMaxBytes    = int64(8 << 30)
)

func remoteIPBlocked(ip net.IP) bool {
	return core.IsBlockedPrivateIP(ip)
}

func remoteDownloadMaxBytes() int64 {
	raw := strings.TrimSpace(os.Getenv("WEBSSH_REMOTE_DOWNLOAD_MAX_BYTES"))
	if raw == "" {
		return defaultRemoteDownloadMaxBytes
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 1<<20 || value > hardRemoteDownloadMaxBytes {
		return defaultRemoteDownloadMaxBytes
	}
	return value
}

func allowPrivateDownloads() bool {
	value, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("WEBSSH_ALLOW_PRIVATE_DOWNLOADS")))
	return value
}

func validateRemoteURL(ctx context.Context, target *url.URL) error {
	if target == nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return fmt.Errorf("only http/https url is supported")
	}
	if _, err := core.ValidateSelfTarget(ctx, target.Hostname()); err != nil {
		return err
	}
	if allowPrivateDownloads() {
		return nil
	}
	_, err := resolvePublicIPs(ctx, target.Hostname())
	return err
}

func resolvePublicIPs(ctx context.Context, hostname string) ([]net.IP, error) {
	ips, err := core.ValidateSelfTarget(ctx, hostname)
	if err != nil {
		return nil, err
	}
	result := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if remoteIPBlocked(ip) {
			return nil, fmt.Errorf("remote host resolves to blocked address %s", ip)
		}
		result = append(result, ip)
	}
	return result, nil
}

func newRemoteDownloadClient() *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if allowPrivateDownloads() {
				ips, selfErr := core.ValidateSelfTarget(ctx, host)
				if selfErr != nil {
					return nil, selfErr
				}
				var lastErr error
				for _, ip := range ips {
					conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if dialErr == nil {
						return conn, nil
					}
					lastErr = dialErr
				}
				return nil, lastErr
			}
			addresses, err := resolvePublicIPs(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range addresses {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}
	client := &http.Client{Transport: transport, Timeout: 30 * time.Minute}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		return validateRemoteURL(req.Context(), req.URL)
	}
	return client
}
