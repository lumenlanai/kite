package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// DecodeStrict 按 schema 严格解码（多余字段与尾随内容一律拒绝）。
func DecodeStrict(raw json.RawMessage, out any) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 65536 || d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid_arguments")
	}
	return nil
}

func DecodeStrictMax(raw json.RawMessage, out any, max int) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > max || d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
		return errors.New("invalid_arguments")
	}
	return nil
}

// Must 把值序列化为 RawMessage（失败回 nil；仅用于内部可控的小 map，不会失败）。
func Must(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
}
