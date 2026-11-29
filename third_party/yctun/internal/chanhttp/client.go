// chanhttp: транспорт туннеля поверх HTTP GET через CDN.
//
// Клиентская сторона:
//   - N воркеров шлют GET /s/<sid>/<nonce>/<b64(sealed frames)> — аплинк;
//     батчат до chunk байт, при простое — пустой heartbeat каждые poll_ms.
//   - стрим-ридер тянет GET /s/<sid>/stream/<nonce> — даунлинк потоком;
//     при обрыве переподключается с backoff и делает session.Resend().
//   - если стрим недоступен — даунлинк едет в телах ответов uplink-запросов.
package chanhttp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"yctun/internal/proto"
)

// maxGetBatchBytes bounds the raw sealed uplink payload per GET request so
// base64url(payload) stays well below both Yandex CDN URI limits and relayd's
// 11,000-byte payload / 16,000-byte path limits, while still fitting a full
// 8 KiB DataChunk frame (~8,359 bytes sealed).
const maxGetBatchBytes = 8500

// ErrSessionGone is returned when the origin responds with HTTP 404 (e.g. after
// IdleTTL expiry or a server restart), signalling that relayc must re-hello.
var ErrSessionGone = errors.New("session gone (404)")

type permanentHTTPError struct{ code int }

func (e *permanentHTTPError) Error() string { return fmt.Sprintf("permanent status %d", e.code) }

type transportError struct{ err error }

func (e *transportError) Error() string { return e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

type ClientCfg struct {
	Chunk      int           // байт на uplink-запрос (после b64 ~ +33%)
	Workers    int           // параллельных uplink-воркеров
	PollMs     int           // интервал heartbeat при простое
	Stream     bool          // использовать стрим-даунлинк
	Streams    int           // число параллельных стримов (умолч. 4)
	PostUplink bool          // аплинк с payload через POST (Functions); пустой poll — GET
	Timeout    time.Duration // таймаут одного GET (умолч. 20s)
}

type Client struct {
	base   *url.URL
	sid    string
	sealer *proto.Sealer
	opener *proto.Opener
	cfg    ClientCfg

	sendCh chan []byte // запечатанные фреймы от session
	onRecv func(proto.Frame)
	// OnReconnect вызывается после обрыва канала (ретрансмит)
	OnReconnect func()
	// OnSessionGone вызывается один раз при HTTP 404 (сессия истекла/потеряна на сервере)
	OnSessionGone func()
	goneOnce      sync.Once

	tr       *http.Transport
	hc       *http.Client // аплинк (с таймаутом)
	streamHC *http.Client // стрим (без таймаута)

	ctx    context.Context
	cancel context.CancelFunc
	stopCh chan struct{}
	doneCh chan struct{}
}

func NewClient(base *url.URL, sid string, sealer *proto.Sealer, opener *proto.Opener, cfg ClientCfg, onRecv func(proto.Frame)) *Client {
	if cfg.Chunk <= 0 {
		cfg.Chunk = 4096
	}
	if !cfg.PostUplink && cfg.Chunk > maxGetBatchBytes {
		cfg.Chunk = maxGetBatchBytes
	}
	if cfg.Workers <= 0 {
		cfg.Workers = 3
	}
	if cfg.PollMs <= 0 {
		cfg.PollMs = 400
	}
	if cfg.Streams <= 0 {
		cfg.Streams = 4
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 12 * time.Second
	}
	tr := &http.Transport{
		Proxy:                 nil, // CDN only; never inherit HTTP(S)_PROXY
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: cfg.Timeout,
		DialContext: (&net.Dialer{
			Timeout:   8 * time.Second,
			KeepAlive: 15 * time.Second,
		}).DialContext,
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Client{
		base:     base,
		sid:      sid,
		sealer:   sealer,
		opener:   opener,
		cfg:      cfg,
		tr:       tr,
		hc:       &http.Client{Transport: tr, Timeout: cfg.Timeout + 3*time.Second, CheckRedirect: RejectRedirect},
		streamHC: &http.Client{Transport: tr, CheckRedirect: RejectRedirect},
		sendCh:   make(chan []byte, 2048),
		onRecv:   onRecv,
		ctx:      ctx,
		cancel:   cancel,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

// Send — запечатанный фрейм на отправку (аплинк).
func (c *Client) Send(b []byte) {
	select {
	case c.sendCh <- b:
	case <-c.stopCh:
	}
}

func (c *Client) Run() {
	defer close(c.doneCh)
	if c.cfg.Stream {
		for i := 0; i < c.cfg.Streams; i++ {
			go c.streamLoop()
		}
	}
	for i := 0; i < c.cfg.Workers; i++ {
		go c.workerLoop()
	}
	<-c.stopCh
}

func (c *Client) Stop() {
	select {
	case <-c.stopCh:
	default:
		c.cancel()
		close(c.stopCh)
	}
	<-c.doneCh
	c.tr.CloseIdleConnections()
}

func (c *Client) notifySessionGone() {
	c.goneOnce.Do(func() {
		log.Print("yctun: session expired on origin (404), requesting re-hello")
		if c.OnSessionGone != nil {
			go c.OnSessionGone()
		}
	})
}

// RejectRedirect prevents a CDN response from sending secrets to another host.
func RejectRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func nonceHex() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// workerLoop: батчит фреймы и шлёт GET; ответ — даунлинк-фреймы.
func (c *Client) workerLoop() {
	ua := pickUA()
	var carry []byte
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}

		var batch [][]byte
		total := 0
		if carry != nil {
			batch = append(batch, carry)
			total = len(carry)
			carry = nil
		}
		if total < c.cfg.Chunk {
			timer := time.NewTimer(2 * time.Millisecond)
		drain:
			for total < c.cfg.Chunk {
				select {
				case b := <-c.sendCh:
					if !c.cfg.PostUplink && len(batch) > 0 && total+len(b) > maxGetBatchBytes {
						carry = b
						break drain
					}
					batch = append(batch, b)
					total += len(b)
					if total >= c.cfg.Chunk {
						break drain
					}
				case <-timer.C:
					break drain
				case <-c.stopCh:
					timer.Stop()
					return
				}
			}
			timer.Stop()
		}

		var body []byte
		if len(batch) > 0 {
			body = concatSealed(batch)
		}
		backoff := 150 * time.Millisecond
		failed := false
		for {
			respBody, err := c.roundTrip(ua, body)
			if err == nil {
				c.parseFrames(respBody)
				if failed && c.OnReconnect != nil {
					go c.OnReconnect()
				}
				break
			}
			if errors.Is(err, ErrSessionGone) {
				c.notifySessionGone()
				return
			}
			var permErr *permanentHTTPError
			if errors.As(err, &permErr) {
				log.Printf("yctun: dropping rejected uplink batch (%v, len=%d)", permErr, len(body))
				break
			}
			var trErr *transportError
			if errors.As(err, &trErr) {
				// Drop potentially half-open/blackholed mobile HTTP/2 sockets.
				c.tr.CloseIdleConnections()
			}
			if !failed {
				log.Printf("yctun: uplink unavailable (%v)", err)
			}
			failed = true
			// Never discard an encrypted batch after a transient CDN failure.
			select {
			case <-c.stopCh:
				return
			case <-time.After(backoff):
			}
			if backoff < 5*time.Second {
				backoff *= 2
			}
		}

		if len(batch) == 0 && carry == nil {
			select {
			case <-c.stopCh:
				return
			case <-time.After(time.Duration(c.cfg.PollMs) * time.Millisecond):
			}
		}
	}
}

func (c *Client) roundTrip(ua string, body []byte) ([]byte, error) {
	nonce := nonceHex()
	p := "/s/" + c.sid + "/" + nonce
	method := http.MethodGet
	var reqBody io.Reader
	if len(body) > 0 {
		if c.cfg.PostUplink {
			method = http.MethodPost
			reqBody = bytes.NewReader(body)
		} else {
			p += "/" + base64.RawURLEncoding.EncodeToString(body)
		}
	}
	reqURL, hdrPath := tunnelRequestURL(c.base, p)
	req, err := http.NewRequestWithContext(c.ctx, method, reqURL, reqBody)
	if err != nil {
		return nil, fmt.Errorf("invalid tunnel request")
	}
	if hdrPath != "" {
		req.Header.Set("X-Yctun-Path", hdrPath)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "*/*")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, &transportError{err: fmt.Errorf("CDN HTTPS request failed")}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, ErrSessionGone
	}
	if resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusRequestURITooLong ||
		resp.StatusCode == http.StatusRequestHeaderFieldsTooLarge {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, &permanentHTTPError{code: resp.StatusCode}
	}
	if resp.StatusCode != 200 && resp.StatusCode != 204 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}

// streamLoop: стрим-даунлинк с переподключением.
func (c *Client) streamLoop() {
	backoff := 300 * time.Millisecond
	ua := pickUA()
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		err := c.streamOnce(ua)
		if err != nil {
			log.Print("yctun: downlink stream unavailable")
			if c.OnReconnect != nil {
				c.OnReconnect()
			}
		}
		select {
		case <-c.stopCh:
			return
		case <-time.After(backoff):
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

func (c *Client) streamOnce(ua string) error {
	reqURL, hdrPath := tunnelRequestURL(c.base, "/s/"+c.sid+"/stream/"+nonceHex())
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return err
	}
	if hdrPath != "" {
		req.Header.Set("X-Yctun-Path", hdrPath)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "*/*")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-c.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	req = req.WithContext(ctx)
	resp, err := c.streamHC.Do(req)
	if err != nil {
		return fmt.Errorf("CDN HTTPS request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 512))
		return fmt.Errorf("stream status %d", resp.StatusCode)
	}
	return c.readFrames(resp.Body)
}

// parseFrames — разобрать тело ответа на AEAD-фреймы.
func (c *Client) parseFrames(body []byte) {
	for {
		total, ok := proto.NextFrameLen(body)
		if !ok {
			return
		}
		c.decode(body[:total])
		body = body[total:]
	}
}

func (c *Client) readFrames(r io.Reader) error {
	var buf bytes.Buffer
	tmp := make([]byte, 32<<10)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			for {
				total, ok := proto.NextFrameLen(buf.Bytes())
				if !ok {
					break
				}
				c.decode(buf.Next(total))
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (c *Client) decode(frame []byte) {
	pt, err := c.opener.Open(frame)
	if err != nil {
		if err != proto.ErrTooOld {
			log.Printf("yctun: decrypt fail: %v", err)
		}
		return
	}
	f, err := proto.DecodeMux(pt)
	if err != nil {
		log.Printf("yctun: mux decode fail: %v", err)
		return
	}
	if f.Type == proto.TypeNop {
		return
	}
	c.onRecv(f)
}

func concatSealed(batch [][]byte) []byte {
	total := 0
	for _, b := range batch {
		total += len(b)
	}
	out := make([]byte, 0, total)
	for _, b := range batch {
		out = append(out, b...)
	}
	return out
}

var uaList = []string{
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
	"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.4 Safari/605.1.15",
	"Mozilla/5.0 (X11; Linux x86_64; rv:127.0) Gecko/20100101 Firefox/127.0",
}

func pickUA() string {
	return uaList[time.Now().UnixNano()%int64(len(uaList))]
}
