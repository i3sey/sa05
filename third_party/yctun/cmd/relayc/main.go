// relayc — клиентская сторона туннеля: SOCKS5 на localhost → GET-туннель
// через Yandex Cloud CDN → relayd на VPS.
package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"yctun/internal/chanhttp"
	"yctun/internal/proto"
	"yctun/internal/session"
	"yctun/internal/socks5"
)

type Config struct {
	BaseURL    string   `json:"base_url"`   // https://dom.sa05.eu.cc
	UserID     string   `json:"user_id"`    // independent per-subscription identity
	PSK        string   `json:"psk"`        // hex
	ServerPub  string   `json:"server_pub"` // hex 32 байта
	Listen     string   `json:"listen"`     // 127.0.0.1:1080
	Chunk      int      `json:"chunk,omitempty"`
	Workers    int      `json:"workers,omitempty"`
	PollMs     int      `json:"poll_ms,omitempty"`
	Stream     *bool    `json:"stream,omitempty"`
	Streams    int      `json:"streams,omitempty"`
	PostUplink *bool    `json:"post_uplink,omitempty"`
	DNSServers []string `json:"dns_servers,omitempty"`
}

func main() {
	configPath := flag.String("config", "relayc.json", "путь к конфигу")
	flag.Parse()
	data, err := os.ReadFile(*configPath)
	if err != nil {
		log.Fatalf("конфиг: %v", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatalf("конфиг: %v", err)
	}
	usePublicDNS(cfg.DNSServers)
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() != "dom.sa05.eu.cc" || base.Port() != "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Path != "" && base.Path != "/") {
		log.Fatal("base_url должен быть https://dom.sa05.eu.cc")
	}
	if cfg.UserID == "" || len(cfg.UserID) > 48 || strings.ContainsAny(cfg.UserID, "/ .") {
		log.Fatal("user_id отсутствует или некорректен")
	}
	if cfg.PostUplink != nil && *cfg.PostUplink {
		log.Fatal("CDN принимает только GET: post_uplink должен быть false")
	}
	psk, err := hex.DecodeString(cfg.PSK)
	if err != nil || len(psk) != 32 {
		log.Fatal("psk должен быть hex (мин. 16 байт)")
	}
	serverPub, err := hex.DecodeString(cfg.ServerPub)
	if err != nil || len(serverPub) != 32 {
		log.Fatal("server_pub должен быть hex (32 байта)")
	}

	stream := false
	if cfg.Stream != nil {
		stream = *cfg.Stream
	}
	postUplink := false
	if cfg.PostUplink != nil {
		postUplink = *cfg.PostUplink
	}

	ctx, cancel := context.WithCancel(context.Background())
	mgr := &tunnelManager{
		base:       base,
		userID:     cfg.UserID,
		psk:        psk,
		serverPub:  serverPub,
		clientCfg: chanhttp.ClientCfg{
			Chunk:      cfg.Chunk,
			Workers:    cfg.Workers,
			PollMs:     cfg.PollMs,
			Stream:     stream,
			Streams:    cfg.Streams,
			PostUplink: postUplink,
		},
		ctx: ctx,
	}
	sid, err := mgr.connect(ctx)
	if err != nil {
		log.Fatal(err)
	}

	srv := &socks5.Server{
		Listen: cfg.Listen,
		Open: func(c context.Context, addr string) (net.Conn, error) {
			st, err := mgr.open(c, addr)
			if err != nil {
				return nil, err
			}
			return &streamConn{Stream: st}, nil
		},
	}
	log.Printf("relayc: SOCKS5 на %s -> %s (sid=%s)", cfg.Listen, cfg.BaseURL, sid)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		log.Printf("останавливаюсь...")
		cancel()
		mgr.stop()
		time.Sleep(300 * time.Millisecond)
		os.Exit(0)
	}()

	if err := srv.Run(ctx); err != nil {
		log.Fatal(err)
	}
}

type tunnelManager struct {
	base      *url.URL
	userID    string
	psk       []byte
	serverPub []byte
	clientCfg chanhttp.ClientCfg
	ctx       context.Context

	mu           sync.RWMutex
	sess         *session.Session
	client       *chanhttp.Client
	reconnecting atomic.Bool
}

func (m *tunnelManager) connect(ctx context.Context) (string, error) {
	ephPriv, ephPub, err := proto.GenStaticKey()
	if err != nil {
		return "", err
	}
	sid := randHex(16)

	ephText := base64.RawURLEncoding.EncodeToString(ephPub[:])
	ts := fmt.Sprint(time.Now().Unix())
	nonce := randHex(16)
	helloPath := "/s/" + sid + "/hello/" + m.userID + "/" + ephText + "/" + ts + "/" + nonce + "/" + hex.EncodeToString(proto.HelloMAC(m.psk, m.userID, sid, ephText, ts, nonce))
	gotPubB64, err := httpGet(ctx, m.base, helloPath)
	if err != nil {
		return "", fmt.Errorf("hello: %w", err)
	}
	gotPub, err := base64.RawURLEncoding.DecodeString(string(gotPubB64))
	if err != nil || len(gotPub) != 32 {
		return "", fmt.Errorf("hello: плохой ответ (%q)", string(gotPubB64))
	}
	if !equalBytes(gotPub, m.serverPub) {
		return "", fmt.Errorf("pubkey сервера не совпал с конфигом! pubhash с сервера: %s",
			proto.PubHash(gotPub))
	}

	c2s, s2c, err := proto.DeriveSessionKeys(ephPriv, [32]byte(m.serverPub), m.psk, m.userID, sid)
	if err != nil {
		return "", err
	}
	sealer, err := proto.NewSealer(c2s)
	if err != nil {
		return "", err
	}
	opener, err := proto.NewOpener(s2c)
	if err != nil {
		return "", err
	}

	sess := session.New(nil)
	t := chanhttp.NewClient(m.base, sid, sealer, opener, m.clientCfg, sess.HandleFrame)
	t.OnReconnect = sess.Resend
	t.OnSessionGone = func() { m.reconnect() }

	go func() {
		for {
			select {
			case <-sess.Done():
				return
			case f := <-sess.Out():
				t.Send(sealer.Seal(proto.EncodeMux(f)))
			}
		}
	}()
	go t.Run()

	m.mu.Lock()
	oldSess := m.sess
	oldClient := m.client
	m.sess = sess
	m.client = t
	m.mu.Unlock()

	if oldSess != nil {
		oldSess.Close()
	}
	if oldClient != nil {
		oldClient.Stop()
	}
	return sid, nil
}

func (m *tunnelManager) reconnect() {
	if !m.reconnecting.CompareAndSwap(false, true) {
		return
	}
	defer m.reconnecting.Store(false)

	// Tear down the dead session right away so active SOCKS streams unblock and retry.
	m.mu.Lock()
	oldSess := m.sess
	oldClient := m.client
	m.sess = nil
	m.client = nil
	m.mu.Unlock()

	if oldSess != nil {
		oldSess.Close()
	}
	if oldClient != nil {
		oldClient.Stop()
	}

	backoff := 500 * time.Millisecond
	for {
		select {
		case <-m.ctx.Done():
			return
		default:
		}
		sid, err := m.connect(m.ctx)
		if err == nil {
			log.Printf("relayc: сессия переустановлена (sid=%s)", sid)
			return
		}
		log.Printf("relayc: re-hello не удался (%v), повтор через %v", err, backoff)
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 10*time.Second {
			backoff *= 2
		}
	}
}

func (m *tunnelManager) open(ctx context.Context, addr string) (*session.Stream, error) {
	m.mu.RLock()
	sess := m.sess
	m.mu.RUnlock()
	if sess == nil {
		return nil, session.ErrClosed
	}
	return sess.Open(ctx, addr)
}

func (m *tunnelManager) stop() {
	m.mu.Lock()
	sess := m.sess
	client := m.client
	m.sess = nil
	m.client = nil
	m.mu.Unlock()
	if sess != nil {
		sess.Close()
	}
	if client != nil {
		client.Stop()
	}
}

// streamConn: session.Stream как net.Conn (для SOCKS-сервера).
type streamConn struct {
	*session.Stream
}

func (c *streamConn) LocalAddr() net.Addr              { return fakeAddr("local") }
func (c *streamConn) RemoteAddr() net.Addr             { return fakeAddr("remote") }
func (c *streamConn) SetDeadline(time.Time) error      { return nil }
func (c *streamConn) SetReadDeadline(time.Time) error  { return nil }
func (c *streamConn) SetWriteDeadline(time.Time) error { return nil }

type fakeAddr string

func (f fakeAddr) Network() string { return "tunnel" }
func (f fakeAddr) String() string  { return string(f) }

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Android (GOOS=android, CGO off) читает resolv.conf → [::1]:53, а netd
// приложениям туда не отвечает. Hello идёт до поднятия SOCKS, поэтому
// резолвим через публичный DNS напрямую — UID клиента исключён из TUN.
// На БС сначала Yandex DNS (77.88.8.8), затем общие фолбэки.
func usePublicDNS(servers []string) {
	if len(servers) == 0 && os.Getenv("GOOS") != "android" && os.Getenv("ANDROID_ROOT") == "" {
		return
	} // desktop uses system resolver
	addresses := make([]string, 0, len(servers)+3)
	for _, ip := range servers {
		if net.ParseIP(ip) != nil {
			addresses = append(addresses, net.JoinHostPort(ip, "53"))
		}
	}
	addresses = append(addresses, "77.88.8.8:53", "8.8.8.8:53", "1.1.1.1:53")
	var dnsCursor atomic.Uint64
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 3 * time.Second}
			start := int((dnsCursor.Add(1) - 1) % uint64(len(addresses)))
			var last error
			for i := 0; i < len(addresses); i++ {
				dns := addresses[(start+i)%len(addresses)]
				c, err := d.DialContext(ctx, "udp", dns)
				if err == nil {
					return c, nil
				}
				last = err
			}
			return nil, last
		},
	}
}

func httpGet(ctx context.Context, base *url.URL, p string) ([]byte, error) {
	reqURL, hdrPath := chanhttp.TunnelRequestURL(base, p)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	if hdrPath != "" {
		req.Header.Set("X-Yctun-Path", hdrPath)
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}, CheckRedirect: chanhttp.RejectRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("CDN HTTPS request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, &statusErr{resp.StatusCode}
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4096))
}

type statusErr struct{ code int }

func (e *statusErr) Error() string { return "http status " + itoa(e.code) }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var x byte
	for i := range a {
		x |= a[i] ^ b[i]
	}
	return x == 0
}
