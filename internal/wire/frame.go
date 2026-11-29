// Package wire implements the process framing shared by source-v1,
// transform-v1, and sink-v1.
package wire

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/textproto"
	"strings"
	"unicode/utf8"
)

type Contract string

const (
	Source    Contract = "source"
	Transform Contract = "transform"
	Sink      Contract = "sink"
)

type Frame struct {
	Contract Contract
	Body     []byte
}

func contentType(c Contract) string {
	if c == Source {
		return "application/json"
	}
	return "application/x-ndjson"
}

// WriteFrame writes a complete v1 frame. Body bytes are validated before any
// output is emitted so callers never produce a partial invalid frame.
func WriteFrame(w io.Writer, c Contract, body []byte) error {
	if err := ValidateBody(c, body); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Contract-ID: %s\nContract-Version: 1\nContent-Type: %s\n\n", c, contentType(c)); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

// ReadFrame consumes exactly one frame through EOF. The current v1 process
// contract is one frame per process invocation; a second frame is trailing data.
func ReadFrame(r io.Reader, want Contract) (Frame, error) {
	br, c, err := readFrameBody(r, want)
	if err != nil {
		return Frame{}, err
	}
	body, err := io.ReadAll(br)
	if err != nil {
		return Frame{}, err
	}
	if !utf8.Valid(body) || bytes.HasPrefix(body, []byte{0xef, 0xbb, 0xbf}) {
		return Frame{}, fmt.Errorf("frame body must be UTF-8 without BOM")
	}
	if err := ValidateBody(want, body); err != nil {
		return Frame{}, err
	}
	return Frame{Contract: c, Body: body}, nil
}

func readFrameBody(r io.Reader, want Contract) (*bufio.Reader, Contract, error) {
	br := bufio.NewReader(r)
	values := map[string]string{}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, "", fmt.Errorf("read frame header: %w", err)
		}
		if line == "\n" {
			break
		}
		line = strings.TrimSuffix(line, "\n")
		if strings.ContainsRune(line, '\r') {
			return nil, "", fmt.Errorf("frame headers must use LF line endings")
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			return nil, "", fmt.Errorf("header folding is prohibited")
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok || key == "" {
			return nil, "", fmt.Errorf("invalid frame header %q", line)
		}
		for _, r := range key {
			if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", r)) {
				return nil, "", fmt.Errorf("invalid frame header name %q", key)
			}
		}
		key = textproto.CanonicalMIMEHeaderKey(key)
		if key == "" {
			return nil, "", fmt.Errorf("invalid header name")
		}
		if _, exists := values[strings.ToLower(key)]; exists {
			return nil, "", fmt.Errorf("duplicate frame header %q", key)
		}
		value = strings.TrimSpace(value)
		if strings.ContainsAny(value, "\r\n") {
			return nil, "", fmt.Errorf("invalid line ending in frame header %q", key)
		}
		values[strings.ToLower(key)] = value
	}
	for _, key := range []string{"contract-id", "contract-version", "content-type"} {
		if _, ok := values[key]; !ok {
			return nil, "", fmt.Errorf("missing frame header %q", key)
		}
	}
	c := Contract(values["contract-id"])
	if c != want || values["contract-version"] != "1" || values["content-type"] != contentType(want) {
		return nil, "", fmt.Errorf("frame contract mismatch: got %s/v%s %s, want %s/v1 %s", c, values["contract-version"], values["content-type"], want, contentType(want))
	}
	return br, c, nil
}

// CopyConvertedFrame validates and streams one transform-v1 frame into a
// sink-v1 frame, retaining at most one JSONL record at a time.
func CopyConvertedFrame(r io.Reader, w io.Writer) error {
	br, _, err := readFrameBody(r, Transform)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Contract-ID: sink\nContract-Version: 1\nContent-Type: %s\n\n", contentType(Sink)); err != nil {
		return err
	}
	first := true
	for {
		line, readErr := br.ReadBytes('\n')
		if len(line) != 0 {
			if !utf8.Valid(line) || (first && bytes.HasPrefix(line, []byte{0xef, 0xbb, 0xbf})) {
				return fmt.Errorf("frame body must be UTF-8 without BOM")
			}
			if bytes.Contains(line, []byte{'\r'}) {
				return fmt.Errorf("body contains CR; physical line endings must be LF")
			}
			bodyLine := bytes.TrimSuffix(line, []byte{'\n'})
			if err := validateRecord(Transform, bodyLine); err != nil {
				return fmt.Errorf("JSONL record: %w", err)
			}
			if err := validateRecord(Sink, bodyLine); err != nil {
				return fmt.Errorf("sink-v1 record: %w", err)
			}
			if _, err := w.Write(line); err != nil {
				return err
			}
			first = false
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	return nil
}

// CopyValidatedFrame forwards a contract frame record-by-record. It emits the
// frame header only after the first record is valid, so an invalid first record
// is never exposed to the next process. Empty streams emit a header at EOF.
func CopyValidatedFrame(r io.Reader, w io.Writer, contract Contract) error {
	br, _, err := readFrameBody(r, contract)
	if err != nil {
		return err
	}
	headerWritten := false
	writeHeader := func() error {
		if headerWritten {
			return nil
		}
		if err := writeFrameHeader(w, contract); err != nil {
			return err
		}
		headerWritten = true
		return nil
	}
	first := true
	for {
		line, readErr := br.ReadBytes('\n')
		if len(line) > 0 {
			if !utf8.Valid(line) || (first && bytes.HasPrefix(line, []byte{0xef, 0xbb, 0xbf})) {
				return fmt.Errorf("frame body must be UTF-8 without BOM")
			}
			if bytes.Contains(line, []byte{'\r'}) {
				return fmt.Errorf("body contains CR; physical line endings must be LF")
			}
			bodyLine := bytes.TrimSuffix(line, []byte{'\n'})
			if err := validateRecord(contract, bodyLine); err != nil {
				return fmt.Errorf("JSONL record: %w", err)
			}
			if err := writeHeader(); err != nil {
				return err
			}
			if _, err := w.Write(line); err != nil {
				return err
			}
			first = false
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	return writeHeader()
}

func writeFrameHeader(w io.Writer, c Contract) error {
	if _, err := fmt.Fprintf(w, "Contract-ID: %s\nContract-Version: 1\nContent-Type: %s\n\n", c, contentType(c)); err != nil {
		return err
	}
	return nil
}
