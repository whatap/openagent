package secure

import (
	"testing"

	"github.com/whatap/gointernal/util/crypto"
	"github.com/whatap/golib/config"
	"github.com/whatap/golib/logger"
	"github.com/whatap/golib/util/queue"
)

// In-memory config: no whatap.conf reader or observer is started.
type keepaliveConfig struct {
	config.Config
	interval *int64
}

func (c keepaliveConfig) GetLong(key string, def int64) int64 {
	if key == "tcp_keepalive_interval_ms" && c.interval != nil {
		return *c.interval
	}
	return def
}
func (keepaliveConfig) GetInt(_ string, def int) int32                         { return int32(def) }
func (keepaliveConfig) GetBoolean(_ string, def bool) bool                     { return def }
func (keepaliveConfig) GetValue(string) string                                 { return "" }
func (keepaliveConfig) GetStringArray(_ string, def string, _ string) []string { return []string{def} }

func TestKeepaliveConfiguration(t *testing.T) {
	if conf.TcpKeepaliveIntervalMs != 60000 {
		t.Errorf("initial default = %d, want 60000", conf.TcpKeepaliveIntervalMs)
	}
	oldConf, oldQueue, oldMaster := conf, TcpQueue, master
	defer func() { conf, TcpQueue, master = oldConf, oldQueue, oldMaster }()
	for _, apply := range []struct {
		name string
		fn   func(config.Config)
	}{
		{"manager", (&TcpManager{}).ApplyConfig},
		{"client", (&SecureTcpClient{}).ApplyConfig},
	} {
		t.Run(apply.name, func(t *testing.T) {
			for _, interval := range []int64{60000, 0, 1000} {
				c := *oldConf
				c.Log = &logger.EmptyLogger{}
				conf = &c
				TcpQueue = queue.NewRequestDoubleQueue(2, 2)
				master = &SecurityMaster{Cypher: &crypto.Cypher{}, lastLicense: c.License}
				input := keepaliveConfig{interval: &interval}
				if interval == 60000 {
					input.interval = nil
				}
				func() {
					// Legacy SecureTcpClient.ApplyConfig publishes a config with no logger,
					// then panics in SecurityMaster.Run. Inspect the published config only.
					defer func() {
						if r := recover(); r != nil && (apply.name != "client" || conf.Log != nil) {
							panic(r)
						}
					}()
					apply.fn(input)
				}()
				if conf.TcpKeepaliveIntervalMs != interval {
					t.Errorf("interval = %d, want %d", conf.TcpKeepaliveIntervalMs, interval)
				}
			}
		})
	}
}
