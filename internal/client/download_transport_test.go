package client

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestBoundedMediaBody(t *testing.T) {
	const limit = 4
	for _, tc := range []struct {
		name  string
		input string
		want  string
		err   error
	}{
		{"within limit", "ab", "ab", nil},
		{"exact limit", "abcd", "abcd", nil},
		{"over limit", "abcde", "abcd", errMediaResponseTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &boundedMediaBody{ReadCloser: io.NopCloser(strings.NewReader(tc.input)), remaining: limit}
			data, err := io.ReadAll(body)
			if string(data) != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("read (%q, %v), want (%q, %v)", data, err, tc.want, tc.err)
			}
		})
	}
}
