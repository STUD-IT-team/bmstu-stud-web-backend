package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"unicode/utf8"
)

const formLimit = 1 << 20

func (s *call) decode(dst any) error { return s.decodeSize(dst, formLimit) }
func (s *call) decodeSize(dst any, limit int64) error {
	body, err := io.ReadAll(http.MaxBytesReader(s.w, s.r.Body, limit))
	if err != nil {
		return err
	}
	return decode(body, dst)
}

// The zero values "", 0 and false are meaningful in full PUTs. Inspect presence
// independently of Go zero values. Only explicitly nullable fields accept null.
func decode(body []byte, dst any) error {
	if !utf8.Valid(body) {
		return invalid
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return invalid
	}
	fields := map[string]bool{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return invalid
		}
		name, ok := key.(string)
		if !ok {
			return invalid
		}
		if _, duplicate := fields[name]; duplicate {
			return invalid
		}
		var data json.RawMessage
		if dec.Decode(&data) != nil {
			return invalid
		}
		fields[name] = bytes.Equal(data, []byte("null"))
	}
	end, err := dec.Token()
	if err != nil || end != json.Delim('}') || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return invalid
	}
	typ := reflect.TypeOf(dst).Elem()
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		null, ok := fields[name]
		if (!ok && f.Tag.Get("input") != "optional") || (null && f.Tag.Get("input") != "nullable") {
			return invalid
		}
		delete(fields, name)
	}
	if len(fields) != 0 {
		return invalid
	}
	dec = json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err = dec.Decode(dst); err != nil {
		return invalid
	}
	return nil
}
func present(v string) bool { return strings.TrimSpace(v) != "" && !strings.ContainsRune(v, 0) }
