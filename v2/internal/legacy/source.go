// Package legacy assesses frozen Squeezarr v1 JSON exports. It never opens a
// media root, launches an executable or connects to a database server.
package legacy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"squeezarr/v2/internal/config"
	"squeezarr/v2/internal/storage"
)

const (
	SourceVersion    = "5.0.1"
	ConverterVersion = "1"
	maxDocument      = 16 << 20 // maximum BSON document size
)

var (
	ErrExport  = errors.New("invalid or unreadable offline export")
	ErrMapping = errors.New("invalid legacy root mapping")
	ErrChanged = errors.New("export or manifest changed")
	ErrBlocked = errors.New("legacy assessment has blocking discrepancies")
)

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hashJSON(value any) string {
	// Only plain structs, slices and string-keyed maps are hashed.
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return digest(data)
}

// Use openat2 for every private input. Never follow symlinks or block on
// device files. The export directory contains exactly three *selected*
// filenames. Nothing else is enumerated or read.
func openInput(path string) (*os.File, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, ErrExport
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, absolute, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, ErrExport
	}
	f := os.NewFile(uintptr(fd), "offline-export")
	if _, err := storage.Inspect(f); err != nil {
		f.Close()
		return nil, ErrExport
	}
	return f, nil
}

// ReadRoots reads a private mapping file. Path is the v1 path prefix, never
// opened. VirtualPath is the v2 matching prefix. The marker is never printed.
func ReadRoots(path string) ([]config.Root, error) {
	f, err := openInput(path)
	if err != nil {
		return nil, ErrMapping
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || !utf8.Valid(data) || !json.Valid(data) {
		return nil, ErrMapping
	}
	// Decoder field matching is case-insensitive and silently accepts
	// duplicate keys. Neither behavior is safe for enrollment bindings.
	var entries []json.RawMessage
	if json.Unmarshal(data, &entries) != nil || len(entries) > 64 {
		return nil, ErrMapping
	}
	roots := make([]config.Root, len(entries))
	for i, raw := range entries {
		fields, err := object(raw)
		if err != nil {
			return nil, ErrMapping
		}
		for name, value := range fields {
			switch name {
			case "id", "name", "path", "virtualPath", "group", "marker":
				if fieldType(value) != "string" {
					return nil, ErrMapping
				}
			default:
				return nil, ErrMapping
			}
		}
		if json.Unmarshal(raw, &roots[i]) != nil {
			return nil, ErrMapping
		}
	}
	return validateRoots(roots)
}

type Document struct {
	Collection string
	ID         string
	Digest     string
	Raw        json.RawMessage
}

type Collection struct {
	Rows   int64  `json:"rows"`
	SHA256 string `json:"sha256"`
	Shape  string `json:"shapeSha256"`
}

var collections = []string{"settings", "files", "jobs"}

func object(raw []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if start, err := decoder.Token(); err != nil || start != json.Delim('{') {
		return nil, ErrExport
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		tok, err := decoder.Token()
		name, ok := tok.(string)
		if err != nil || !ok || len(name) > 256 || len(fields) >= 4096 || fields[name] != nil {
			return nil, ErrExport
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, ErrExport
		}
		fields[name] = value
	}
	return fields, nil
}

func fieldType(raw []byte) string {
	switch raw[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 't', 'f':
		return "bool"
	case 'n':
		return "null"
	default:
		return "number"
	}
}

type fields map[string]json.RawMessage

func (v fields) id(collection string) string {
	var id string
	key := map[string]string{"settings": "settingsId", "files": "fileId", "jobs": "jobId"}[collection]
	if json.Unmarshal(v[key], &id) != nil {
		return ""
	}
	return id
}

type visitor func(Document, fields, int64) error

// Mongo's standard relaxed JSON export is newline-delimited or a JSON
// array. The decoder can buffer across objects. Resetting its read budget
// before each record bounds allocation even for an unterminated document.
func readCollection(ctx context.Context, dir, collection string, visit visitor) (Collection, error) {
	var out Collection
	f, err := openInput(filepath.Join(dir, collection+".json"))
	if err != nil {
		return out, fmt.Errorf("%s: %w", collection, err)
	}
	defer f.Close()
	before, err := storage.Inspect(f)
	if err != nil {
		return out, ErrExport
	}
	checksum := sha256.New()
	input := bufio.NewReader(io.TeeReader(f, checksum))
	array := false
	for {
		b, err := input.Peek(1)
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, ErrExport
		}
		if !strings.ContainsRune(" \t\r\n", rune(b[0])) {
			array = b[0] == '['
			break
		}
		input.Discard(1)
	}
	limited := &io.LimitedReader{R: input, N: maxDocument + 1}
	decoder := json.NewDecoder(limited)
	if array {
		if _, err := decoder.Token(); err != nil {
			return out, ErrExport
		}
	}
	shape := map[string]int64{}
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		limited.N = maxDocument + 1
		var raw json.RawMessage
		if array && !decoder.More() {
			end, err := decoder.Token()
			if err != nil || end != json.Delim(']') || decoder.Decode(&raw) != io.EOF || limited.N == 0 {
				return out, ErrExport
			}
			break
		}
		err := decoder.Decode(&raw)
		if !array && err == io.EOF && limited.N > 0 {
			break
		}
		if err != nil || len(raw) > maxDocument || !utf8.Valid(raw) {
			return out, fmt.Errorf("%s row %d: %w", collection, out.Rows+1, ErrExport)
		}
		values, err := object(raw)
		if err != nil {
			return out, fmt.Errorf("%s row %d: %w", collection, out.Rows+1, ErrExport)
		}
		for name, value := range values {
			if len(name) > 256 || len(shape) > 4096 {
				return out, ErrExport
			}
			shape[name+"/"+fieldType(value)]++
		}
		out.Rows++
		doc := Document{Collection: collection, ID: fields(values).id(collection), Digest: digest(raw), Raw: raw}
		if err := visit(doc, values, out.Rows); err != nil {
			return out, err
		}
	}
	after, err := storage.Inspect(f)
	if err != nil || before.Identity != after.Identity {
		return out, ErrChanged
	}
	out.SHA256 = hex.EncodeToString(checksum.Sum(nil))
	out.Shape = hashJSON(shape)
	return out, nil
}

// Replay is the only path to the private archive. Both the individual
// document fingerprints and the complete export must match the assessment.
func (s *Snapshot) Replay(ctx context.Context, visit func(Document) error) error {
	for _, collection := range collections {
		info, err := readCollection(ctx, s.source, collection, func(doc Document, _ fields, _ int64) error {
			if s.records[collection][doc.ID] != doc.Digest {
				return ErrChanged
			}
			return visit(doc)
		})
		if err != nil {
			return err
		}
		if s.Report.Manifest.Collections[collection] != info {
			return ErrChanged
		}
	}
	return nil
}

// Legacy Mongoose Number fields are often exported with a trailing .0.
// Never round a byte count by converting through float64.
type integer int64

func (n *integer) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		*n = 0
		return nil
	}
	if len(raw) > 64 {
		return ErrExport
	}
	if at := bytes.IndexAny(raw, "eE"); at >= 0 {
		exponent, err := strconv.Atoi(string(raw[at+1:]))
		if err != nil || exponent < -64 || exponent > 64 {
			return ErrExport
		}
		rational, ok := new(big.Rat).SetString(string(raw))
		if !ok || !rational.IsInt() || !rational.Num().IsInt64() || rational.Sign() < 0 {
			return ErrExport
		}
		*n = integer(rational.Num().Int64())
		return nil
	}
	whole, frac, _ := strings.Cut(string(raw), ".")
	if strings.Trim(frac, "0") != "" {
		return ErrExport
	}
	parsed, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || parsed < 0 {
		return ErrExport
	}
	*n = integer(parsed)
	return nil
}
