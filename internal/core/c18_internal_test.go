package core

import (
	"testing"
	"time"

	frmeter "github.com/3dl-dev/freerouter/internal/meter"
)

// TestStreamDeadlineEnforcesC18 asserts the router's effective stream deadline is ALWAYS
// strictly below the linked library's reservation TTL (contract CONTRACT-EGRESS-4 / C-18),
// for the default AND for a misconfiguration that tries to set it at/above the TTL. This is
// the router-side enforcement of the numeric coupling the pivot introduced.
func TestStreamDeadlineEnforcesC18(t *testing.T) {
	ttl := frmeter.ReservationTTL()
	if ttl <= 0 {
		t.Fatalf("linked ReservationTTL = %v, want > 0", ttl)
	}

	// Unset → the seam default, which must be < TTL.
	def := (&Config{}).streamMaxDuration()
	if def <= 0 || def >= ttl {
		t.Fatalf("default stream deadline %v must be in (0, %v)", def, ttl)
	}

	// A misconfiguration at/above the TTL is clamped back below it (never honored).
	over := (&Config{StreamMaxDuration: ttl + time.Minute}).streamMaxDuration()
	if over >= ttl {
		t.Fatalf("configured deadline >= TTL must be clamped below %v, got %v", ttl, over)
	}

	// A sane custom value below the TTL is honored as-is.
	custom := 5 * time.Minute
	if custom >= ttl {
		t.Skip("custom fixture value not below TTL on this build")
	}
	if got := (&Config{StreamMaxDuration: custom}).streamMaxDuration(); got != custom {
		t.Fatalf("valid custom deadline = %v, want %v (honored)", got, custom)
	}
}
