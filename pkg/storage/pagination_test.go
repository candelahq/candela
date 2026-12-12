package storage_test

import (
	"math"
	"testing"
	"time"

	"github.com/candelahq/candela/pkg/storage"
)

func TestPageCursor_RoundTrip(t *testing.T) {
	original := storage.PageCursor{
		Timestamp: time.Date(2026, 7, 26, 10, 0, 0, 0, time.UTC),
		ID:        "trace-abc-123",
	}
	token := storage.EncodePageCursor(original)
	if token == "" {
		t.Fatal("expected non-empty token")
	}

	decoded, err := storage.DecodePageCursor(token)
	if err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if !decoded.Timestamp.Equal(original.Timestamp) {
		t.Errorf("timestamp mismatch: %v != %v", decoded.Timestamp, original.Timestamp)
	}
	if decoded.ID != original.ID {
		t.Errorf("ID mismatch: %q != %q", decoded.ID, original.ID)
	}
}

func TestPageCursor_EmptyToken(t *testing.T) {
	c, err := storage.DecodePageCursor("")
	if err != nil {
		t.Fatalf("empty token should not error: %v", err)
	}
	if c.ID != "" {
		t.Errorf("expected empty ID for empty token, got %q", c.ID)
	}
}

func TestPageCursor_InvalidToken(t *testing.T) {
	_, err := storage.DecodePageCursor("not-valid-base64!!!")
	if err == nil {
		t.Fatal("expected error for invalid token")
	}

	_, err = storage.DecodePageCursor("bm90LWpzb24") // base64 of "not-json"
	if err == nil {
		t.Fatal("expected error for non-JSON token")
	}
}

func TestPageCursor_NonFiniteSortFloatStripped(t *testing.T) {
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		v := bad
		tok := storage.EncodePageCursor(storage.PageCursor{
			Timestamp: time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC),
			ID:        "trace-1",
			SortFloat: &v,
		})
		if tok == "" {
			t.Fatalf("expected non-empty token for non-finite %v", bad)
		}
		decoded, err := storage.DecodePageCursor(tok)
		if err != nil {
			t.Fatalf("DecodePageCursor(%v): %v", bad, err)
		}
		if decoded.SortFloat != nil {
			t.Fatalf("expected nil SortFloat for %v, got %v", bad, *decoded.SortFloat)
		}
		if decoded.ID != "trace-1" {
			t.Fatalf("ID = %q, want trace-1", decoded.ID)
		}
	}
}
