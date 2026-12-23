package logaudit_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/IbiliAze/storelet/internal/adapters/driven/logaudit"
	"github.com/IbiliAze/storelet/internal/ports"
)

func TestOneEntryIsOneLine(t *testing.T) {
	var out bytes.Buffer
	sink := logaudit.New(&out)
	sink.Record(t.Context(), ports.AuditEntry{
		At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Client: "web", Action: "read", Bucket: "receipts",
		Target: "u/1.pdf\n{\"forged\":true}", Decision: "deny", Outcome: "forbidden",
	})
	sink.Record(t.Context(), ports.AuditEntry{Action: "sweep", Decision: "allow", Outcome: "ok"})

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d lines, want 2:\n%s", len(lines), out.String())
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"time": "2026-01-02T03:04:05Z", "msg": "audit", "client": "web", "action": "read", "bucket": "receipts",
		"target": "u/1.pdf\n{\"forged\":true}", "decision": "deny", "outcome": "forbidden",
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %q", k, got[k], want)
		}
	}
	if strings.Contains(lines[1], `"client"`) || strings.Contains(lines[1], `"bucket"`) {
		t.Errorf("empty fields are left out: %s", lines[1])
	}
}

func TestTheRequestIDIsKept(t *testing.T) {
	var out bytes.Buffer
	sink := logaudit.New(&out)
	sink.Record(ports.WithRequestID(t.Context(), "req-1"), ports.AuditEntry{Action: "read"})
	if !strings.Contains(out.String(), `"request_id":"req-1"`) {
		t.Errorf("no request id: %s", out.String())
	}
}

type broken struct{}

func (broken) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestAFullDiskDoesNotStopARequest(t *testing.T) {
	logaudit.New(broken{}).Record(t.Context(), ports.AuditEntry{Action: "read"})
}
