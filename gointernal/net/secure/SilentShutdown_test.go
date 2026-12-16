package secure

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/whatap/gointernal/util/crypto"
	"github.com/whatap/golib/io"
	"github.com/whatap/golib/lang/pack"
)

// Register before senderFixture so its workers join before we reset shared state.
func resetShutdownAfterTest(t *testing.T) {
	t.Cleanup(func() {
		lock.Lock()
		defer lock.Unlock()
		senderStopped = false
		activeShutdown.Store(nil)
	})
}

func TestSilentShutdownWire(t *testing.T) {
	for _, level := range []int32{0, 128} {
		t.Run(map[int32]string{0: "plain", 128: "encrypted"}[level], func(t *testing.T) {
			resetShutdownAfterTest(t)
			peer, stop := senderFixture(t, 0, func() {
				master.PCODE, master.OID = 123, -456
				secSession.TRANSFER_KEY = 789
				conf.CypherLevel = level
				secSession.Cypher = crypto.NewCypher(make([]byte, 16), 0)
				session.publishShutdownTarget(session.client, level)
			})
			SendSilentShutdown()
			stop()
			frame, err := readSenderFrame(peer, time.Second)
			if err != nil {
				t.Fatalf("missing shutdown frame: %v", err)
			}
			if frame[0] != 1 || frame[1] != NET_SECURE_CYPHER ||
				binary.BigEndian.Uint64(frame[2:10]) != 123 ||
				int32(binary.BigEndian.Uint32(frame[10:14])) != -456 ||
				binary.BigEndian.Uint32(frame[14:18]) != 789 {
				t.Fatalf("wrong shutdown header: %x", frame[:22])
			}
			body := frame[22:]
			if level > 0 {
				body = secSession.Cypher.Decrypt(body)
			}
			p, ok := pack.ToPack(body).(*pack.EventPack)
			if !ok || p.Title != "SILENT_SHUTDOWN" || p.Pcode != 123 || p.Oid != -456 || p.Time <= 0 {
				t.Fatalf("wrong shutdown event: %+v", p)
			}
			if _, err := readSenderFrame(peer, 100*time.Millisecond); err == nil {
				t.Fatal("duplicate shutdown frame")
			}
		})
	}
}

func TestSilentShutdownNegotiatedLevel(t *testing.T) {
	resetShutdownAfterTest(t)
	var request []byte
	key := bytes.Repeat([]byte{7}, 16)
	peer, stop := senderFixture(t, 0, func() {
		master.PCODE, master.OID = 123, -456
		master.Cypher = crypto.NewCypher(make([]byte, 16), 0)
		conf.CypherLevel = 128
		var level int32
		request, level = session.keyReset()
		reply := io.NewDataOutputX().WriteInt(789).WriteBlob(key).WriteInt(0).WriteInt(0).ToByteArray()
		updateNetCypherKey(master.Cypher.Encrypt(reply), level)
		// Simulate config replacement after key exchange, before publication.
		reloaded := *conf
		reloaded.CypherLevel = 0
		conf = &reloaded
		session.publishShutdownTarget(session.client, level)
	})
	if len(request) < 22 || request[1] != NET_KEY_RESET {
		t.Fatal("expected an encrypted key request")
	}
	SendSilentShutdown()
	stop()
	frame, err := readSenderFrame(peer, time.Second)
	if err != nil {
		t.Fatalf("missing shutdown frame: %v", err)
	}
	if bytes.Contains(frame[22:], []byte("SILENT_SHUTDOWN")) {
		t.Fatal("plaintext shutdown on encrypted session after reload")
	}
	body := crypto.NewCypher(key, 0).Decrypt(frame[22:])
	p, ok := pack.ToPack(body).(*pack.EventPack)
	if !ok || p.Title != "SILENT_SHUTDOWN" || binary.BigEndian.Uint32(frame[14:18]) != 789 {
		t.Fatal("shutdown did not use the negotiated key")
	}
}

func TestSilentShutdownNoPlaintextFallback(t *testing.T) {
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	var out bytes.Buffer
	target := &shutdownTarget{conn: conn, writer: bufio.NewWriter(&out), pcode: 123, oid: -456, level: 128, cypher: &crypto.Cypher{}}
	target.send(time.Now().Add(time.Second))
	if out.Len() != 0 || target.writer.Buffered() != 0 {
		t.Fatal("inactive cipher allowed plaintext shutdown")
	}
}

func TestSilentShutdownStaleTarget(t *testing.T) {
	old, next := net.Pipe()
	defer old.Close()
	defer next.Close()
	var out bytes.Buffer
	writer := bufio.NewWriter(&out)
	activeShutdown.Store(&shutdownTarget{conn: old, writer: writer, pcode: 123, oid: -456})
	t.Cleanup(func() { activeShutdown.Store(nil) })
	done := make(chan struct{})
	go func() { defer close(done); SendSilentShutdown() }()
	select {
	case send := <-shutdownRequests:
		// Reconnect between handoff and execution. Neither connection may get it.
		activeShutdown.Store(&shutdownTarget{conn: next, writer: writer, pcode: 123, oid: -456})
		send()
		<-done
	case <-done:
		t.Fatal("shutdown request was not handed off")
	}
	if out.Len() != 0 || writer.Buffered() != 0 {
		t.Fatal("stale shutdown request wrote a frame")
	}
}

func TestSilentShutdownStopsAllSenders(t *testing.T) {
	resetShutdownAfterTest(t)
	peer, stop := senderFixture(t, 0, func() {
		master.PCODE, master.OID = 123, -456
		session.publishShutdownTarget(session.client, 0)
	})
	SendSilentShutdown()
	frame, err := readSenderFrame(peer, time.Second)
	if err != nil || frame[1] != NET_SECURE_CYPHER || pack.ToPack(frame[22:]).(*pack.EventPack).Title != "SILENT_SHUTDOWN" {
		t.Fatalf("expected shutdown marker first: %v", err)
	}

	// The fixture has three workers. Even one starting after the flush must exit
	// without consuming telemetry, sending a time sync or waiting for cancellation.
	Send(NET_SECURE_CYPHER, pack.NewEventPack(), true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	runSendContext(ctx)
	stop()
	if extra, err := readSenderFrame(peer, 100*time.Millisecond); err == nil {
		t.Errorf("frame after shutdown marker: code=%#x", extra[1])
	}
	if n := TcpQueue.Size1(); n != 1 {
		t.Errorf("post-shutdown queue size = %d, want 1", n)
	}
	if ctx.Err() != nil {
		t.Error("late sender did not exit on shutdown")
	}
}

func TestSilentShutdownDisconnected(t *testing.T) {
	// Neither boot nor a dial holding sessionLock may block termination.
	sessionLock.Lock()
	defer sessionLock.Unlock()
	start := time.Now()
	SendSilentShutdown()
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("disconnected shutdown took %v", elapsed)
	}
}

func TestSilentShutdownBlockedSender(t *testing.T) {
	// A busy sender cannot accept the handoff. No late request may remain.
	activeShutdown.Store(&shutdownTarget{pcode: 123, oid: -456})
	t.Cleanup(func() { activeShutdown.Store(nil) })
	start := time.Now()
	SendSilentShutdown()
	if elapsed := time.Since(start); elapsed < time.Second || elapsed > 2*time.Second {
		t.Fatalf("shutdown grace = %v, want 1-2s", elapsed)
	}
	select {
	case <-shutdownRequests:
		t.Fatal("shutdown request survived its deadline")
	default:
	}
}
