package secure

import (
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/whatap/golib/io"
	"github.com/whatap/golib/logger"
)

type recoveryLogger struct {
	logger.EmptyLogger
	lines []string
}

func (l *recoveryLogger) Println(id string, args ...interface{}) {
	l.lines = append(l.lines, id+fmt.Sprint(args...))
}

func TestReadRecoveryLogs(t *testing.T) {
	for _, kind := range []string{"EOF", "timeout", "unexpected panic"} {
		t.Run(kind, func(t *testing.T) {
			oldConf, oldSession := conf, session
			c := *conf
			log := &recoveryLogger{}
			c.Log, c.TcpSoTimeout = log, 20
			conf = &c
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			session = &TcpSession{client: client, in: io.NewDataInputNet(client)}
			defer func() { conf, session = oldConf, oldSession }()
			if kind == "EOF" {
				server.Close()
			}
			if kind == "unexpected panic" {
				session.in = nil
			}
			if got := session.Read(); got != empty {
				t.Fatalf("Read = %v, want empty", got)
			}
			if session.IsOpen() {
				t.Fatal("read failure did not close session")
			}
			var recovery []string
			for _, line := range log.lines {
				if strings.Contains(line, "WA183") {
					recovery = append(recovery, line)
				}
			}
			if len(recovery) != 1 {
				t.Fatalf("recovery logs = %v", recovery)
			}
			hasStack := strings.Contains(recovery[0], "goroutine ")
			if kind == "unexpected panic" {
				if !hasStack {
					t.Fatal("unexpected panic lost stack")
				}
			} else if hasStack || strings.ContainsAny(recovery[0], "\r\n") {
				t.Fatalf("expected single-line recovery without stack: %s", recovery[0])
			}
		})
	}
}
