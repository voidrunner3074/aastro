package aastro

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestParseByteSize(t *testing.T) {
	valid := []struct {
		in   string
		want ByteSize
	}{
		{"0", 0},
		{"512", 512},
		{"512B", 512},
		{"64KiB", 64 << 10},
		{"5MiB", 5 << 20},
		{"2GiB", 2 << 30},
		{"1KB", 1000},
		{"5MB", 5_000_000},
		{"1GB", 1_000_000_000},
		{" 5 MiB ", 5 << 20},
	}

	for _, tt := range valid {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseByteSize(tt.in)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	for _, in := range []string{"", "MiB", "5 TB", "1.5MiB", "-1", "5mib", "9999999999GiB"} {
		t.Run("rejects "+in, func(t *testing.T) {
			_, err := ParseByteSize(in)
			assert.Error(t, err)
		})
	}
}

func TestByteSize_YAML(t *testing.T) {
	t.Run("accepts an integer or a string with a unit", func(t *testing.T) {
		var v struct {
			A ByteSize `yaml:"a"`
			B ByteSize `yaml:"b"`
		}

		require.NoError(t, yaml.Unmarshal([]byte("a: 1024\nb: 5MiB\n"), &v))
		assert.Equal(t, KiB, v.A)
		assert.Equal(t, 5*MiB, v.B)
	})

	t.Run("marshals to the largest exact binary unit", func(t *testing.T) {
		for size, want := range map[ByteSize]string{
			0:          "0",
			1000:       "1000",
			KiB:        "1KiB",
			5 * MiB:    "5MiB",
			1536 * KiB: "1536KiB",
			2 * GiB:    "2GiB",
		} {
			out, err := yaml.Marshal(size)
			require.NoError(t, err)
			assert.Equal(t, want+"\n", string(out))
		}
	})

	t.Run("round-trips", func(t *testing.T) {
		out, err := yaml.Marshal(1536 * KiB)
		require.NoError(t, err)

		var back ByteSize
		require.NoError(t, yaml.Unmarshal(out, &back))
		assert.Equal(t, 1536*KiB, back)
	})
}
