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
	for _, unit := range []string{"abc", "中", " ", "🙂", "❤️", "e\u0301", "👨‍👩‍👧‍👦"} {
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

func TestCountTokenRunsMixedBoundaries(t *testing.T) {
	for _, text := range []string{
		strings.Repeat("Some ordinary text. 你好 12345\n", 3000),
		strings.Repeat("isn't  A's: 👋❤️...\r\n\tde\u0301jà_vu() + 2e3\n", 1300),
		strings.Repeat("0123456789", 6500),
		strings.Repeat("❤️", 1166),
		strings.Repeat("abc", 2333),
		strings.Repeat("👨‍👩‍👧‍👦", 280),
	} {
		for _, model := range []string{"gpt-4", "gpt-4o"} {
			enc := getTokenEncoder(model)
			want, err := enc.Count(text)
			if err != nil {
				t.Fatal(err)
			}
			got, err := countTokenRuns(t.Context(), text, func(chunk string) (int, error) {
				if len(chunk) > maxTokenChunkBytes || !utf8.ValidString(chunk) {
					t.Fatalf("invalid chunk size %d", len(chunk))
				}
				return enc.Count(chunk)
			})
			if err != nil || got != want {
				t.Fatalf("%s text %q: got %d want %d, err %v", model, text[:15], got, want, err)
			}
		}
	}
}

func TestCountTokenRunsCancellationInsideCount(t *testing.T) {
	for _, text := range []string{"short", strings.Repeat("word ", 400), strings.Repeat("ordinary text. 你好 12345\n", 36000)} {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		n, err := countTokenRuns(ctx, text, func(chunk string) (int, error) {
			calls++
			if len(chunk) > maxTokenChunkBytes {
				t.Fatalf("unbounded chunk: %d", len(chunk))
			}
			cancel()
			return 7, nil
		})
		cancel()
		if n != 0 || !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("length=%d, count=%d, calls=%d, err=%v", len(text), n, calls, err)
		}
	}
}
