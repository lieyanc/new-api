package service

import (
	"context"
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
// quadratic in the length of a single pre-tokenized piece. Split only long
// runs so ordinary text keeps its original token boundaries.
const maxRunBytes = 1024

func countTokenRuns(ctx context.Context, text string, count func(string) (int, error)) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(text) <= maxRunBytes {
		return count(text)
	}

	total, start := 0, 0
	class, runStart := runNone, 0
	// Reuse adjacent identical chunks only within this call. Never retain
	// prompt text in the shared encoder cache.
	var previous string
	var previousCount int
	for i, r := range text {
		current := runClassOf(r)
		if current != class {
			class, runStart = current, i
			continue
		}
		if class == runNumber || i-runStart+utf8.RuneLen(r) <= maxRunBytes {
			continue
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		chunk := text[start:i]
		if chunk != previous {
			n, err := count(chunk)
			if err != nil {
				return 0, err
			}
			previous, previousCount = chunk, n
		}
		total += previousCount
		start, runStart = i, i
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n, err := count(text[start:])
	if err != nil {
		return 0, err
	}
	return total + n, nil
}

type runClass int

const (
	runNone runClass = iota
	runLetter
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
	case unicode.IsLetter(r) || unicode.IsMark(r):
		return runLetter
	case unicode.IsNumber(r):
		return runNumber
	case unicode.IsSpace(r):
		return runSpace
	default:
		return runSymbol
	}
}
