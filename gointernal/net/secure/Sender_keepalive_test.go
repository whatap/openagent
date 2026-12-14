package secure

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	stdio "io"
	"net"
	"sync"
	"testing"
	"time"

	golibio "github.com/whatap/golib/io"
	"github.com/whatap/golib/lang/pack"
	"github.com/whatap/golib/logger"
	"github.com/whatap/golib/util/queue"
)

// Use only a loopback socket and preinstalled inert singletons. No agent boot,
// configuration file, handshake, or collector credentials are involved.
func senderFixture(t *testing.T, interval int64, setup ...func()) (net.Conn, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	peer, err := listener.Accept()
	if err != nil {
		client.Close()
		t.Fatal(err)
	}
	oldConf, oldQueue, oldSession, oldMaster, oldSecurity := conf, TcpQueue, session, master, secSession
	c := *conf
	c.Log = &logger.EmptyLogger{}
	c.TcpKeepaliveIntervalMs = interval
	c.CypherLevel = 0
	c.TcpSoSendTimeout = 1000
	c.NetSendMaxBytes = 4096
	c.NetFailoverRetrySendDataEnabled = false
	conf = &c
	TcpQueue = queue.NewRequestDoubleQueue(int(c.NetSendQueue1Size), int(c.NetSendQueue2Size))
	master, secSession = &SecurityMaster{}, &SecuritySession{}
	session = &TcpSession{client: client, wr: bufio.NewWriter(client), RetryQueue: queue.NewRequestQueue(4), LastConnectedTime: time.Now().UnixMilli()}
	session.in = golibio.NewDataInputNet(client)
	session.lastFlushedTime.Store(session.LastConnectedTime)
	for _, fn := range setup {
		fn()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < 3; i++ {
		workers.Add(1)
		go func() { defer workers.Done(); runSendContext(ctx) }()
	}
	go func() { workers.Wait(); close(done) }()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("sender did not stop")
		}
	}
	t.Cleanup(func() {
		stop()
		client.Close()
		peer.Close()
		conf, TcpQueue, session, master, secSession = oldConf, oldQueue, oldSession, oldMaster, oldSecurity
	})
	return peer, stop
}

func readSenderFrame(peer net.Conn, idle time.Duration) ([]byte, error) {
	peer.SetReadDeadline(time.Now().Add(idle))
	header := make([]byte, 22)
	if _, err := stdio.ReadFull(peer, header); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(header[18:22])
	if n > 4096 {
		return nil, stdio.ErrShortBuffer
	}
	body := make([]byte, n)
	_, err := stdio.ReadFull(peer, body)
	return append(header, body...), err
}

func TestSenderIdleKeepalive(t *testing.T) {
	peer, _ := senderFixture(t, 1000)
	last := time.Now()
	for i := 0; i < 4; i++ {
		frame, err := readSenderFrame(peer, 3*time.Second)
		if err != nil {
			peer.Close()
			t.Fatalf("idle proxy closed before keepalive %d: %v", i, err)
		}
		elapsed := time.Since(last)
		if elapsed < 800*time.Millisecond || elapsed > 2*time.Second {
			t.Errorf("keepalive spacing = %v", elapsed)
		}
		last = time.Now()
		if len(frame) != 30 || frame[1] != 0xfe {
			t.Fatalf("not a NET_TIME_SYNC frame: %x", frame)
		}
		stamp := int64(binary.BigEndian.Uint64(frame[22:]))
		if delta := time.Now().UnixMilli() - stamp; delta < 0 || delta > 1000 {
			t.Errorf("invalid sync timestamp delta %d", delta)
		}
	}
}

func TestSenderIdleKeepaliveDisabled(t *testing.T) {
	peer, stop := senderFixture(t, 0)
	_, err := readSenderFrame(peer, 3*time.Second)
	if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatalf("disabled keepalive should let idle proxy expire: %v", err)
	}
	peer.Close()
	stop()
}

func TestSenderClosedSessionDoesNotSendKeepalive(t *testing.T) {
	log := &recoveryLogger{}
	peer, stop := senderFixture(t, 100, func() {
		session.client = nil
		conf.Log = log
	})
	_, err := readSenderFrame(peer, 500*time.Millisecond)
	if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatalf("closed session sent data: %v", err)
	}
	stop()
	if len(log.lines) != 0 {
		t.Fatalf("idle sender attempted a closed session: %v", log.lines)
	}
}

func TestSenderQueuedDataPreservesTimeSync(t *testing.T) {
	for _, interval := range []int64{0, 1000} {
		t.Run(fmt.Sprint(interval), func(t *testing.T) {
			p := pack.NewEventPack()
			p.Title = "synthetic telemetry"
			peer, _ := senderFixture(t, interval, func() {
				TcpQueue.Put1(TcpSend{flag: NET_SECURE_CYPHER, pack: p, flush: true})
			})
			syncFrame, err := readSenderFrame(peer, time.Second)
			if err != nil || syncFrame[1] != NET_TIME_SYNC {
				t.Fatalf("initial time sync: %x, %v", syncFrame, err)
			}
			data, err := readSenderFrame(peer, time.Second)
			if err != nil || data[1] != NET_SECURE_CYPHER || !bytes.Equal(data[22:], pack.ToBytesPack(p)) {
				t.Fatalf("data frame changed: %x, %v", data, err)
			}
			if interval > 0 {
				start := time.Now()
				next, err := readSenderFrame(peer, 2*time.Second)
				if err != nil || next[1] != NET_TIME_SYNC {
					t.Fatalf("idle sync after data: %x, %v", next, err)
				}
				if time.Since(start) < 800*time.Millisecond {
					t.Fatal("data did not postpone keepalive")
				}
			}
		})
	}
}

func TestSenderKeepaliveResponsesRenewReadDeadline(t *testing.T) {
	peer, _ := senderFixture(t, 200, func() { conf.TcpSoTimeout = 700 })
	for i := 0; i < 6; i++ {
		response := make(chan *TcpReturn, 1)
		go func() { response <- session.Read() }()
		frame, err := readSenderFrame(peer, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		peer.SetWriteDeadline(time.Now().Add(time.Second))
		if _, err := peer.Write(frame); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-response:
			if got == empty || got.Code != NET_TIME_SYNC || !bytes.Equal(got.Data, frame[22:]) {
				t.Fatalf("time sync response = %v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("reader did not finish")
		}
	}
}
