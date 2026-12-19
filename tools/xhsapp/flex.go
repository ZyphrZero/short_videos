package xhsapp

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// The App API mixes strings, numbers and booleans for the same field across
// app versions. These tolerant scalar types keep decoding from failing on a
// single mismatched field.

type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	s = strings.Trim(s, `"`)
	if s == "" {
		*f = 0
		return nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt(n)
		return nil
	}
	if fl, err := strconv.ParseFloat(s, 64); err == nil {
		*f = flexInt(fl)
		return nil
	}
	return fmt.Errorf("xhsapp: flexInt cannot parse %q", s)
}

func (f flexInt) Int() int     { return int(f) }
func (f flexInt) Int64() int64 { return int64(f) }

type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	s = strings.Trim(s, `"`)
	if s == "" {
		*f = 0
		return nil
	}
	fl, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("xhsapp: flexFloat cannot parse %q", s)
	}
	*f = flexFloat(fl)
	return nil
}

func (f flexFloat) Float64() float64 { return float64(f) }

type flexBool bool

func (f *flexBool) UnmarshalJSON(b []byte) error {
	s := strings.ToLower(strings.Trim(strings.TrimSpace(string(b)), `"`))
	switch s {
	case "", "null", "0", "false":
		*f = false
	case "1", "true":
		*f = true
	default:
		return fmt.Errorf("xhsapp: flexBool cannot parse %q", s)
	}
	return nil
}

func (f flexBool) Bool() bool { return bool(f) }

type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var out string
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return err
		}
		*f = flexString(out)
		return nil
	}
	*f = flexString(strings.Trim(s, `"`))
	return nil
}

func (f flexString) String() string { return string(f) }
