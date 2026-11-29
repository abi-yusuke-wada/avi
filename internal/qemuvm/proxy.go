package qemuvm

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// httpsProxy lets the guest fetch public packages without giving it a route to
// the host or private networks. QEMU forwards one guest port to this socket.
type httpsProxy struct {
	server *http.Server
	cancel context.CancelFunc
}

func startHTTPSProxy(socket string) (*httpsProxy, error) {
	interfaces, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	local := make(map[netip.Addr]bool, len(interfaces))
	for _, address := range interfaces {
		if prefix, err := netip.ParsePrefix(address.String()); err == nil {
			local[prefix.Addr().Unmap()] = true
		}
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    16 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			connectHTTPS(ctx, local, w, r)
		}),
	}
	go server.Serve(listener)
	return &httpsProxy{server: server, cancel: cancel}, nil
}

func (p *httpsProxy) Close() {
	p.cancel()
	_ = p.server.Close()
}

func connectHTTPS(proxyContext context.Context, local map[netip.Addr]bool, w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if r.Method != http.MethodConnect || err != nil || host == "" || port != "443" {
		http.Error(w, "only HTTPS CONNECT to port 443 is allowed", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	upstream, err := dialPublicHTTPS(ctx, local, host)
	if err != nil {
		http.Error(w, "could not connect to a public HTTPS address", http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	client, buffer, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	stop := context.AfterFunc(proxyContext, func() {
		_ = client.Close()
		_ = upstream.Close()
	})
	defer stop()
	if _, err := buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := buffer.Flush(); err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(upstream, buffer.Reader)
		_ = upstream.CloseWrite()
	}()
	_, _ = io.Copy(client, upstream)
}

func dialPublicHTTPS(ctx context.Context, local map[netip.Addr]bool, host string) (*net.TCPConn, error) {
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	var dialer net.Dialer
	for _, address := range addresses {
		address = address.Unmap()
		if local[address] || !isPublicIPv4(address) {
			continue
		}
		// Connect to the checked IP, so a DNS rebinding cannot change the
		// destination between the policy check and connect.
		conn, err := dialer.DialContext(ctx, "tcp4", net.JoinHostPort(address.String(), "443"))
		if err == nil {
			return conn.(*net.TCPConn), nil
		}
	}
	return nil, errors.New("no available public IPv4 address")
}

var reservedIPv4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func isPublicIPv4(address netip.Addr) bool {
	if !address.Is4() || !address.IsGlobalUnicast() || address.IsPrivate() {
		return false
	}
	for _, reserved := range reservedIPv4 {
		if reserved.Contains(address) {
			return false
		}
	}
	return true
}
