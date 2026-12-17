package open

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"open-agent/pkg/healthevent"
	"open-agent/pkg/rdsevent"
)

// The collectors BootOpenAgent starts read their own sections and, while a
// section is omitted or says enabled: false, send nothing to AWS and write no
// state file. Any AWS request (STS, RDS, Health) would reach the stub.
func TestAWSEventCollectorsStayIdleWhileTheirSectionsAreOff(t *testing.T) {
	var requests int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		http.Error(w, "unexpected AWS request", http.StatusInternalServerError)
	}))
	defer stub.Close()
	dir := t.TempDir()
	for key, value := range map[string]string{
		"AWS_ENDPOINT_URL":            stub.URL,
		"AWS_ACCESS_KEY_ID":           "AKIDTEST",
		"AWS_SECRET_ACCESS_KEY":       "test-secret",
		"AWS_REGION":                  "us-east-1",
		"AWS_EC2_METADATA_DISABLED":   "true",
		"AWS_CONFIG_FILE":             filepath.Join(dir, "config"),
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "credentials"),
		"AWS_PROFILE":                 "",
	} {
		t.Setenv(key, value)
	}

	for name, sections := range map[string]map[string]map[string]interface{}{
		"rds off, health omitted": {
			rdsevent.SectionName: {"enabled": false, "regions": []interface{}{"ap-northeast-2"}},
		},
		"rds omitted, health off": {
			healthevent.SectionName: {"enabled": false, "region": "us-east-1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			read := make(chan string, 64)
			startAWSEventCollectors(func(name string) map[string]interface{} {
				select {
				case read <- name:
				default:
				}
				return sections[name]
			}, home)

			seen := make(map[string]bool)
			deadline := time.After(5 * time.Second)
			for !seen[rdsevent.SectionName] || !seen[healthevent.SectionName] {
				select {
				case name := <-read:
					seen[name] = true
				case <-deadline:
					t.Fatalf("sections read: %v; want both collectors started on their own section", seen)
				}
			}
			if len(seen) != 2 {
				t.Fatalf("sections read: %v", seen)
			}
			// The first round of each collector has decided by now.
			time.Sleep(200 * time.Millisecond)
			if n := atomic.LoadInt32(&requests); n != 0 {
				t.Fatalf("%d AWS request(s) with every section off", n)
			}
			if entries, _ := os.ReadDir(home); len(entries) != 0 {
				t.Fatalf("files written to the home directory: %v", entries)
			}
		})
	}
}
