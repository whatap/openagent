package secure

import (
	"bufio"
	"bytes"
	"net"
	"sync/atomic"
	"time"

	"github.com/whatap/gointernal/util/crypto"
	"github.com/whatap/golib/lang/pack"
)

// Publish one handshake as a unit. A termination signal must never initialize
// networking, wait on a dial, or mix one connection's identity with another's key.
type shutdownTarget struct {
	conn             net.Conn
	writer           *bufio.Writer
	pcode            int64
	oid, transferKey int32
	level            int32
	cypher           *crypto.Cypher
}

var activeShutdown atomic.Pointer[shutdownTarget]
var shutdownRequests = make(chan func())

func (s *TcpSession) publishShutdownTarget(conn net.Conn, level int32) {
	m, key := GetSecurityMaster(), GetSecuritySession()
	activeShutdown.Store(&shutdownTarget{
		conn: conn, writer: s.wr, pcode: m.PCODE, oid: m.OID,
		transferKey: key.TRANSFER_KEY, level: level, cypher: key.Cypher,
	})
}

// SendSilentShutdown requests one best-effort flush on the current connection.
// The handoff and socket write share a deadline; never retry on reconnect.
func SendSilentShutdown() {
	target := activeShutdown.Load()
	if target == nil || target.pcode == 0 || target.oid == 0 {
		return
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	done := make(chan struct{})
	select {
	case shutdownRequests <- func() {
		defer close(done)
		if activeShutdown.Load() == target {
			target.send(deadline)
		}
	}:
	case <-timer.C:
		return
	}
	select {
	case <-done:
	case <-timer.C:
	}
}

func (t *shutdownTarget) send(deadline time.Time) {
	p := pack.NewEventPack()
	p.Pcode, p.Oid, p.Time = t.pcode, t.oid, time.Now().UnixMilli()
	p.Level, p.Title = pack.INFO, "SILENT_SHUTDOWN"
	var body []byte
	switch t.level {
	case 0:
		body = pack.ToBytesPack(p)
	case 128, 192, 256:
		if t.cypher == nil {
			return
		}
		plain := pack.ToBytesPackECB(p, int(t.level/8))
		body = t.cypher.Encrypt(plain)
		// An inactive Cypher returns its input unchanged.
		if len(body) == 0 || bytes.Equal(body, plain) {
			return
		}
	default:
		return
	}
	if err := t.conn.SetWriteDeadline(deadline); err != nil {
		return
	}
	if _, err := t.writer.Write(agentFrame(NET_SECURE_CYPHER, t.pcode, t.oid, t.transferKey, body)); err == nil {
		_ = t.writer.Flush()
	}
}
