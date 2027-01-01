package signet

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"unicode/utf8"
)

// BackendAdmissionMaxFrame bounds decoded authority messages and helper IPC.
const BackendAdmissionMaxFrame = 65536

var (
	admissionUUID    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	admissionKey     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	admissionDigest  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	errAdmissionJSON = errors.New("invalid backend admission JSON")
)

// DecodeBackendAdmissionJSON rejects duplicate/unknown fields, invalid UTF-8,
// excessive nesting and trailing values before decoding a bounded JSON value.
func DecodeBackendAdmissionJSON(data []byte, out any) error {
	if len(data) == 0 || len(data) > BackendAdmissionMaxFrame || !utf8.Valid(data) {
		return errAdmissionJSON
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	remaining := BackendAdmissionMaxFrame
	var scan func(int) error
	scan = func(depth int) error {
		remaining--
		if depth > 16 || remaining < 0 {
			return errAdmissionJSON
		}
		t, err := dec.Token()
		if err != nil {
			return errAdmissionJSON
		}
		d, ok := t.(json.Delim)
		if !ok {
			return nil
		}
		switch d {
		case '{':
			seen := make(map[string]struct{})
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return errAdmissionJSON
				}
				name, ok := key.(string)
				if !ok {
					return errAdmissionJSON
				}
				if _, ok := seen[name]; ok {
					return errAdmissionJSON
				}
				seen[name] = struct{}{}
				if err := scan(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for dec.More() {
				if err := scan(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errAdmissionJSON
		}
		end, err := dec.Token()
		if err != nil || d == '{' && end != json.Delim('}') || d == '[' && end != json.Delim(']') {
			return errAdmissionJSON
		}
		return nil
	}
	if err := scan(0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errAdmissionJSON
	}
	dec = json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return errAdmissionJSON
	}
	return nil
}

func admissionFields(data []byte, names ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := DecodeBackendAdmissionJSON(data, &fields); err != nil || fields == nil || len(fields) != len(names) {
		return nil, errAdmissionJSON
	}
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return nil, errAdmissionJSON
		}
	}
	return fields, nil
}

func admissionDecimal(s string) bool {
	if s == "" || len(s) > 19 || len(s) > 1 && s[0] == '0' {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

func admissionAtLeast(a, b string) bool {
	if !admissionDecimal(a) || !admissionDecimal(b) {
		return false
	}
	x, _ := strconv.ParseInt(a, 10, 64)
	y, _ := strconv.ParseInt(b, 10, 64)
	return x >= y
}
