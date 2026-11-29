package chanhttp

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yctun/internal/proto"
)

func TestGetBatchNeverExceedsMaxGetBatchBytes(t *testing.T) {
	key := make([]byte, 32)
	sealer, err := proto.NewSealer(key)
	if err != nil {
		t.Fatal(err)
	}
	opener, err := proto.NewOpener(key)
	if err != nil {
		t.Fatal(err)
	}
	srvOpener, err := proto.NewOpener(key)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var maxPayload int
	var received []byte
	var badStatus atomic.Int32
	done := make(chan struct{})

	// Exact reproduction of the 3800 + 8192 frame combo that previously caused
	// a >11,000-byte batch -> HTTP 400 -> permanent worker deadlock.
	want1 := bytes.Repeat([]byte("A"), 3800)
	want2 := bytes.Repeat([]byte("B"), 8192)
	want3 := bytes.Repeat([]byte("C"), 8192)
	wantTotal := len(want1) + len(want2) + len(want3)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.URL.Path) > 16000 {
			badStatus.Add(1)
			http.Error(w, "path too long", 400)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/s/"), "/")
		if len(parts) == 3 {
			payload, err := base64.RawURLEncoding.DecodeString(parts[2])
			if err != nil || len(payload) > 11000 {
				badStatus.Add(1)
				http.Error(w, "payload too large", 400)
				return
			}
			mu.Lock()
			if len(payload) > maxPayload {
				maxPayload = len(payload)
			}
			for len(payload) > 0 {
				n, ok := proto.NextFrameLen(payload)
				if !ok {
					break
				}
				pt, err := srvOpener.Open(payload[:n])
				if err == nil {
					if f, err := proto.DecodeMux(pt); err == nil && f.Type == proto.TypeData {
						received = append(received, f.Data...)
					}
				}
				payload = payload[n:]
			}
			if len(received) >= wantTotal {
				select {
				case <-done:
				default:
					close(done)
				}
			}
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	base, _ := url.Parse(ts.URL)
	c := NewClient(base, strings.Repeat("a", 32), sealer, opener, ClientCfg{
		Chunk:   4096,
		Workers: 1,
		PollMs:  20,
	}, func(proto.Frame) {})

	// Pre-fill sendCh before starting worker so the drain loop sees all frames together.
	c.Send(sealer.Seal(proto.EncodeMux(proto.Frame{Stream: 1, Type: proto.TypeData, Seq: 0, Data: want1})))
	c.Send(sealer.Seal(proto.EncodeMux(proto.Frame{Stream: 1, Type: proto.TypeData, Seq: 1, Data: want2})))
	c.Send(sealer.Seal(proto.EncodeMux(proto.Frame{Stream: 1, Type: proto.TypeData, Seq: 2, Data: want3})))

	go c.Run()
	defer c.Stop()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for frames; worker likely deadlocked on oversized batch")
	}

	if bad := badStatus.Load(); bad != 0 {
		t.Fatalf("server rejected %d oversized requests", bad)
	}
	mu.Lock()
	defer mu.Unlock()
	if maxPayload > maxGetBatchBytes {
		t.Fatalf("batch payload %d exceeded maxGetBatchBytes %d", maxPayload, maxGetBatchBytes)
	}
	if len(received) != wantTotal {
		t.Fatalf("received %d bytes, want %d", len(received), wantTotal)
	}
}

func TestSessionGoneTriggersCallbackOnceOn404(t *testing.T) {
	key := make([]byte, 32)
	sealer, _ := proto.NewSealer(key)
	opener, _ := proto.NewOpener(key)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer ts.Close()

	base, _ := url.Parse(ts.URL)
	c := NewClient(base, strings.Repeat("b", 32), sealer, opener, ClientCfg{
		Chunk:   4096,
		Workers: 3,
		PollMs:  20,
	}, func(proto.Frame) {})

	var calls atomic.Int32
	called := make(chan struct{})
	c.OnSessionGone = func() {
		if calls.Add(1) == 1 {
			close(called)
		}
	}

	go c.Run()
	defer c.Stop()

	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("OnSessionGone was not called on HTTP 404")
	}
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("OnSessionGone called %d times, want 1", n)
	}
}

func TestPermanent400DoesNotDeadlockWorker(t *testing.T) {
	key := make([]byte, 32)
	sealer, _ := proto.NewSealer(key)
	opener, _ := proto.NewOpener(key)

	var reqs atomic.Int32
	secondOK := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqs.Add(1)
		if n == 1 {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		select {
		case <-secondOK:
		default:
			close(secondOK)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()

	base, _ := url.Parse(ts.URL)
	c := NewClient(base, strings.Repeat("c", 32), sealer, opener, ClientCfg{
		Chunk:   4096,
		Workers: 1,
		PollMs:  20,
	}, func(proto.Frame) {})
	c.Send(sealer.Seal(proto.EncodeMux(proto.Frame{Stream: 1, Type: proto.TypeData, Data: []byte("hi")})))

	go c.Run()
	defer c.Stop()

	select {
	case <-secondOK:
	case <-time.After(2 * time.Second):
		t.Fatal("worker stuck retrying permanent HTTP 400")
	}
}
