package aastro

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ByteSize is a size in bytes.
type ByteSize int64 //nolint:recvcheck // because amm.. umm..

const (
	KiB ByteSize = 1 << 10
	MiB ByteSize = 1 << 20
	GiB ByteSize = 1 << 30
)

var byteUnits = []struct {
	suffix string
	size   ByteSize
}{
	// Longer suffixes first, so "KiB" is not mistaken for "B".
	{"KiB", KiB}, {"MiB", MiB}, {"GiB", GiB},
	{"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000},
	{"B", 1},
}

func ParseByteSize(s string) (ByteSize, error) {
	s = strings.TrimSpace(s)

	num, unit := s, ByteSize(1)

	for _, u := range byteUnits {
		if trimmed, ok := strings.CutSuffix(s, u.suffix); ok {
			num, unit = strings.TrimSpace(trimmed), u.size
			break
		}
	}

	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size %q: want an integer with an optional unit (B, KB, KiB, MB, MiB, GB, GiB)", s)
	}

	if n < 0 {
		return 0, fmt.Errorf("invalid byte size %q: must not be negative", s)
	}

	if n > math.MaxInt64/int64(unit) {
		return 0, fmt.Errorf("invalid byte size %q: too large", s)
	}

	return ByteSize(n) * unit, nil
}

func (b *ByteSize) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return errors.New("byte size must be a scalar")
	}

	size, err := ParseByteSize(value.Value)
	if err != nil {
		return err
	}

	*b = size

	return nil
}

// MarshalYAML keeps the largest binary unit that represents the value
// exactly, so a config dump reads like what was written.
func (b ByteSize) MarshalYAML() (any, error) {
	if s := b.String(); strings.HasSuffix(s, "B") {
		return s, nil
	}

	return int64(b), nil
}

func (b ByteSize) String() string {
	for _, u := range []struct {
		suffix string
		size   ByteSize
	}{{"GiB", GiB}, {"MiB", MiB}, {"KiB", KiB}} {
		if b != 0 && b%u.size == 0 {
			return strconv.FormatInt(int64(b/u.size), 10) + u.suffix
		}
	}

	return strconv.FormatInt(int64(b), 10)
}
