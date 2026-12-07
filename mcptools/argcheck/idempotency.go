package argcheck

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
)

// Idempotency is transport metadata, never part of a business result journal.
type Idempotency struct {
	Key      string `json:"key"`
	Derived  bool   `json:"derived"`
	Replayed bool   `json:"replayed"`
}

// ContentHash canonicalizes objects and exact decimal numbers without float64
// rounding or exponent expansion. JSON tokens retain their type and structure.
func ContentHash(obj map[string]any) (string, error) {
	copy := copyMap(obj)
	delete(copy, "idempotencyKey")
	raw, err := json.Marshal(copy)
	if err != nil {
		return "", err
	}
	value, err := decode(raw)
	if err != nil {
		return "", err
	}
	var walk func(any) (any, error)
	walk = func(v any) (any, error) {
		switch n := v.(type) {
		case json.Number:
			token := n.String()
			sign := ""
			if strings.HasPrefix(token, "-") {
				sign = "-"
				token = token[1:]
			}
			mantissa, expText := token, "0"
			if at := strings.IndexAny(token, "eE"); at >= 0 {
				mantissa, expText = token[:at], token[at+1:]
			}
			exp := new(big.Int)
			if _, ok := exp.SetString(expText, 10); !ok {
				return nil, fmt.Errorf("invalid exponent")
			}
			if at := strings.IndexByte(mantissa, '.'); at >= 0 {
				exp.Sub(exp, big.NewInt(int64(len(mantissa)-at-1)))
				mantissa = mantissa[:at] + mantissa[at+1:]
			}
			digits := strings.TrimLeft(mantissa, "0")
			if digits == "" {
				return json.Number("0"), nil
			}
			trimmed := strings.TrimRight(digits, "0")
			exp.Add(exp, big.NewInt(int64(len(digits)-len(trimmed))))
			return json.Number(sign + trimmed + "e" + exp.String()), nil
		case map[string]any:
			for key, item := range n {
				out, err := walk(item)
				if err != nil {
					return nil, err
				}
				n[key] = out
			}
		case []any:
			for i, item := range n {
				out, err := walk(item)
				if err != nil {
					return nil, err
				}
				n[i] = out
			}
		}
		return v, nil
	}
	value, err = walk(value)
	if err != nil {
		return "", err
	}
	canonical, err := json.Marshal(value) // encoding/json sorts object keys.
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}
