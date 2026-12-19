package proc

import (
	"strings"
	"testing"
)

func TestHostLaunchEnvStripsManagedAndOldMarkers(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"CARDEX_MANAGED_EXECUTOR=1",
		"cardex_managed_executor=1",
		"CARDEX_SCHED_HOST=1",
		"CARDEX_SCHED_ATTEMPT=stale-attempt",
		"CARDEX_HOME=/old/home",
		"cardex_home=/old/home2",
		"KEEP_ME=ok",
	}
	got := HostLaunchEnv(base, "/new/home", "a-123")
	var homes, hosts, attempts int
	for _, kv := range got {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		if strings.EqualFold(k, ManagedExecutorEnv) {
			t.Fatalf("managed marker leaked into host env: %q", kv)
		}
		switch strings.ToUpper(k) {
		case "CARDEX_HOME":
			homes++
			if v != "/new/home" {
				t.Fatalf("unexpected CARDEX_HOME=%q", v)
			}
		case "CARDEX_SCHED_HOST":
			hosts++
			if v != "1" {
				t.Fatalf("unexpected CARDEX_SCHED_HOST=%q", v)
			}
		case "CARDEX_SCHED_ATTEMPT":
			attempts++
			if v != "a-123" {
				t.Fatalf("unexpected CARDEX_SCHED_ATTEMPT=%q", v)
			}
		}
	}
	if homes != 1 || hosts != 1 || attempts != 1 {
		t.Fatalf("expected unique markers (1,1,1), got homes=%d hosts=%d attempts=%d env=%v", homes, hosts, attempts, got)
	}
}
