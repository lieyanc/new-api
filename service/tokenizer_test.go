package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCountTextTokenOrdinary(t *testing.T) {
	text := strings.Repeat("Hello, 统计 tokens! 👋 123.45\nfunc main() {}\n", 100)
	for _, model := range []string{"gpt-4", "gpt-4o"} {
		want, err := getTokenEncoder(model).Count(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := CountTextToken(text, model); got != want {
			t.Errorf("%s: got %d, want %d", model, got, want)
		}
	}
}

func TestCountTokenRunsLongText(t *testing.T) {
	for _, unit := range []string{"abc", "中", " ", "🙂"} {
		text := strings.Repeat(unit, 5000)
		got, err := countTokenRuns(t.Context(), text, func(chunk string) (int, error) {
			if len(chunk) > maxRunBytes || !utf8.ValidString(chunk) {
				t.Fatalf("invalid chunk of %d bytes", len(chunk))
			}
			return utf8.RuneCountInString(chunk), nil
		})
		if err != nil || got != utf8.RuneCountInString(text) {
			t.Errorf("unit %q: got %d, err %v", unit, got, err)
		}
	}
}

func TestCountTokenRunsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	n, err := countTokenRuns(ctx, strings.Repeat("文", 1200), func(string) (int, error) {
		calls++
		cancel()
		return 10, nil
	})
	if !errors.Is(err, context.Canceled) || n != 0 || calls != 1 {
		t.Fatalf("count=%d calls=%d err=%v", n, calls, err)
	}
}
