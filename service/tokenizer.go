package service

import (
	"context"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/tiktoken-go/tokenizer"
	"github.com/tiktoken-go/tokenizer/codec"
)

// tokenEncoderMap won't grow after initialization
var defaultTokenEncoder tokenizer.Codec

// tokenEncoderMap is used to store token encoders for different models
var tokenEncoderMap = make(map[string]tokenizer.Codec)

// tokenEncoderMutex protects tokenEncoderMap for concurrent access
var tokenEncoderMutex sync.RWMutex

func InitTokenEncoders() {
	common.SysLog("initializing token encoders")
	defaultTokenEncoder = codec.NewCl100kBase()
	common.SysLog("token encoders initialized")
}

func getTokenEncoder(model string) tokenizer.Codec {
	// First, try to get the encoder from cache with read lock
	tokenEncoderMutex.RLock()
	if encoder, exists := tokenEncoderMap[model]; exists {
		tokenEncoderMutex.RUnlock()
		return encoder
	}
	tokenEncoderMutex.RUnlock()

	// If not in cache, create new encoder with write lock
	tokenEncoderMutex.Lock()
	defer tokenEncoderMutex.Unlock()

	// Double-check if another goroutine already created the encoder
	if encoder, exists := tokenEncoderMap[model]; exists {
		return encoder
	}

	// Create new encoder
	modelCodec, err := tokenizer.ForModel(tokenizer.Model(model))
	if err != nil {
		// Cache the default encoder for this model to avoid repeated failures
		tokenEncoderMap[model] = defaultTokenEncoder
		return defaultTokenEncoder
	}

	// Cache the new encoder
	tokenEncoderMap[model] = modelCodec
	return modelCodec
}

// Adapted from QuantumNous/new-api tokenkit (bb28f2cca). BPE merging is
// quadratic for a single long piece. Also bound calls for ordinary text so
// cancellation doesn't have to wait for an entire multi-megabyte prompt.
const (
	maxRunBytes        = 1024
	maxTokenChunkBytes = 32 << 10
)

func countTokenRuns(ctx context.Context, text string, count func(string) (int, error)) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(text) <= maxRunBytes {
		n, err := count(text)
		if canceled := ctx.Err(); canceled != nil {
			return 0, canceled
		}
		return n, err
	}

	// Cache only adjacent identical chunks within this request.
	var previous string
	var previousCount, total, start int
	flush := func(end int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := text[start:end]
		if chunk != previous {
			n, err := count(chunk)
			if err != nil {
				return err
			}
			previous, previousCount = chunk, n
		}
		total += previousCount
		start = end
		return ctx.Err()
	}

	var wordStart, symbolStart, spaceStart, baseStart, digits int
	var prev runClass
	for i, r := range text {
		class := runClassOf(r)
		end := i + utf8.RuneLen(r)
		// Marks can belong to words (o200k) or symbols (cl100k).
		if class != runLetter && class != runMark {
			wordStart = end
		}
		if class != runSymbol && class != runMark {
			symbolStart = end
		}
		if class != runSpace {
			spaceStart = end
		}
		runStart := max(start, min(wordStart, symbolStart, spaceStart))
		// Leave leading spaces with the next word and keep numeric triples intact.
		if end-runStart > maxRunBytes {
			cut := i
			if class == runMark && baseStart > runStart && i-baseStart < 64 {
				cut = baseStart
			} else {
				cut = alignedRunEnd(text, runStart, i)
			}
			if err := flush(cut); err != nil {
				return 0, err
			}
		} else if end-start > maxTokenChunkBytes || i-start >= maxTokenChunkBytes/2 && tokenBoundary(prev, class, r, digits) {
			if err := flush(i); err != nil {
				return 0, err
			}
		}
		if class == runNumber {
			digits++
		} else {
			digits = 0
		}
		if class != runMark {
			baseStart = i
		}
		prev = class
	}
	if err := flush(len(text)); err != nil {
		return 0, err
	}
	return total, nil
}

// A forced split inside a repeating unit can change its BPE count and
// defeats the adjacent-chunk cache. Look for a short period in a bounded
// prefix and verify it against the whole run before moving the boundary.
func alignedRunEnd(text string, start, end int) int {
	const window = 64
	run := text[start:end]
	if len(run) < 2*window {
		return end
	}
	period := strings.Index(run[1:2*window], run[:window]) + 1
	if period > 1 && len(run)%period != 0 && run[period:] == run[:len(run)-period] {
		return end - len(run)%period
	}
	return end
}

func tokenBoundary(prev, class runClass, r rune, digits int) bool {
	return (prev == runLetter && (class == runSpace || class == runSymbol && r != '\'')) ||
		(prev == runNumber && (class != runNumber || digits%3 == 0)) ||
		(class == runNumber && prev != runNumber) ||
		(prev == runSymbol && class == runSpace && r != '\r' && r != '\n')
}

type runClass int

const (
	runLetter runClass = iota + 1
	runMark
	runNumber
	runSpace
	runSymbol
)

// runClassOf groups runes the way tiktoken's pre-tokenizer joins them into
// pieces. Digits are split into groups of three by the encoder itself.
func runClassOf(r rune) runClass {
	if r < utf8.RuneSelf {
		switch {
		case 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z':
			return runLetter
		case '0' <= r && r <= '9':
			return runNumber
		case r == ' ' || '\t' <= r && r <= '\r':
			return runSpace
		default:
			return runSymbol
		}
	}
	switch {
	case unicode.IsMark(r):
		return runMark
	case unicode.IsLetter(r):
		return runLetter
	case unicode.IsNumber(r):
		return runNumber
	case unicode.IsSpace(r):
		return runSpace
	default:
		return runSymbol
	}
}
