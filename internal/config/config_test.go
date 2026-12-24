package config_test

import (
	"testing"

	"github.com/navanchauhan/yarrr/internal/config"
	"github.com/navanchauhan/yarrr/internal/domain"
)

func TestDefaultConfigValidatesAndEnforcesInvariants(t *testing.T) {
	cfg := config.Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}
	if cfg.Usenet.RouteUsenetViaVPN {
		t.Fatalf("expected route_usenet_via_vpn default false")
	}

	badVPN := cfg
	badVPN.AirVPN.FailClosed = false
	if err := badVPN.Validate(); err == nil {
		t.Fatalf("expected error when airvpn.fail_closed=false")
	}

	badWAL := cfg
	badWAL.Database.WALMode = false
	if err := badWAL.Validate(); err == nil {
		t.Fatalf("expected error when database.wal_mode=false")
	}

	badReloc := cfg
	badReloc.BitTorrent.ZeroDuplicationRelocate = false
	if err := badReloc.Validate(); err == nil {
		t.Fatalf("expected error when zero_duplication_relocate=false")
	}
}

func TestSecretRedaction(t *testing.T) {
	raw := "connecting with api_key=supersecret123 and password:my-nntp-password-99"
	redacted := domain.RedactSecrets(raw, "my-nntp-password-99")
	if redacted == raw || redacted != "connecting with api_key=[REDACTED] and password:[REDACTED]" {
		t.Fatalf("unexpected redaction result: %q", redacted)
	}

	// ADV-05: Strip apikey/passkey/token query params from indexer download URLs
	nzbURL := "https://api.nzbgeek.info/api?t=get&id=12345&apikey=SUPER_SECRET_NZBGEEK_KEY"
	clean := domain.SanitizeDownloadURL(nzbURL)
	if clean != "https://api.nzbgeek.info/api?id=12345&t=get" {
		t.Fatalf("ADV-05 expected apikey stripped, got %q", clean)
	}
}
