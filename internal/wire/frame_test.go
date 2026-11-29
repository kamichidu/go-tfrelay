package wire

import (
	"bytes"
	"strings"
	"testing"
)

func TestFrameRoundTripAndEmptyStream(t *testing.T) {
	for _, tc := range []struct {
		contract Contract
		body     string
	}{
		{Source, `{"ir_version":1,"snapshot_kind":"state","resources":[]}`},
		{Transform, ""}, {Sink, ""},
	} {
		var buf bytes.Buffer
		if err := WriteFrame(&buf, tc.contract, []byte(tc.body)); err != nil {
			t.Fatal(err)
		}
		frame, err := ReadFrame(&buf, tc.contract)
		if err != nil {
			t.Fatal(err)
		}
		if string(frame.Body) != tc.body {
			t.Fatalf("body=%q want %q", frame.Body, tc.body)
		}
	}
}

func TestFrameRejectsBadFramingAndDuplicateKeys(t *testing.T) {
	validHead := "Contract-ID: transform\nContract-Version: 1\nContent-Type: application/x-ndjson\n\n"
	for name, input := range map[string]string{
		"folding":                  "Contract-ID: transform\n continuation\nContract-Version: 1\nContent-Type: application/x-ndjson\n\n",
		"duplicate-header":         "Contract-ID: transform\ncontract-id: transform\nContract-Version: 1\nContent-Type: application/x-ndjson\n\n",
		"second-frame":             validHead + `{"metadata":{},"data":{}}` + "\n" + validHead,
		"nested-duplicate":         validHead + `{"metadata":{},"data":{"x":{"a":1,"a":2}}}` + "\n",
		"CRLF":                     strings.ReplaceAll(validHead, "\n", "\r\n") + "{\"metadata\":{},\"data\":{}}\n",
		"CRLF-header-LF-separator": strings.ReplaceAll(strings.TrimSuffix(validHead, "\n\n"), "\n", "\r\n") + "\n{\"metadata\":{},\"data\":{}}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadFrame(strings.NewReader(input), Transform); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestIdentityConversionAndRecordShape(t *testing.T) {
	body := []byte("{\"metadata\":{},\"data\":{}}\n")
	converted, err := ConvertFrame(body, Transform, Sink)
	if err != nil || !bytes.Equal(converted, body) {
		t.Fatalf("converted=%q err=%v", converted, err)
	}
	if err := ValidateBody(Transform, []byte(`{"metadata":{}}`+"\n")); err == nil {
		t.Fatal("missing data accepted")
	}
}
