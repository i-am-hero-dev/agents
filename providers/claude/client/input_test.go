package client

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// A 1x1 PNG.
var onePixelPNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

func TestBlocks(t *testing.T) {
	bs, sum, err := blocks([]Part{{Text: "look"}, {Image: &Image{Data: onePixelPNG}}, {File: "notes.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(bs) != 2 || bs[0].Source.MediaType != "image/png" || bs[0].Source.Type != "base64" || bs[1].Text != "look\n@notes.txt" {
		t.Fatalf("blocks = %+v", bs)
	}
	if sum != "look [image image/png, 70 bytes] @notes.txt" {
		t.Fatalf("summary = %q", sum)
	}

	big := bytes.Repeat([]byte{0}, MaxImageBytes+1)
	many := make([]Part, MaxImages+1)
	for i := range many {
		many[i] = Part{Image: &Image{MediaType: "image/png", Data: onePixelPNG}}
	}
	huge := make([]Part, 7)
	for i := range huge {
		huge[i] = Part{Text: strings.Repeat("x", 5<<20)}
	}
	for _, c := range []struct {
		name  string
		parts []Part
		part  int
		want  string
	}{
		{"none", nil, -1, "no parts"},
		{"empty part", []Part{{}}, 0, "exactly one"},
		{"two fields", []Part{{Text: "a", File: "b"}}, 0, "exactly one"},
		{"file with space", []Part{{Text: "a"}, {File: "my notes.txt"}}, 1, "white space"},
		{"empty image", []Part{{Image: &Image{}}}, 0, "empty image"},
		{"big image", []Part{{Image: &Image{Data: big}}}, 0, "the limit is"},
		{"not an image", []Part{{Image: &Image{Data: []byte("hello, plain text")}}}, 0, `"text/plain; charset=utf-8" is not one of`},
		{"wrong declared type", []Part{{Image: &Image{MediaType: "image/tiff", Data: onePixelPNG}}}, 0, "image/tiff"},
		{"too many images", many, MaxImages, "more than 20 images"},
		{"message too large", huge, -1, "message is"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := blocks(c.parts)
			var ie *InputError
			if !errors.Is(err, ErrInvalidInput) || !errors.As(err, &ie) || ie.Part != c.part || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v (part %v), want part %d and %q", err, ie, c.part, c.want)
			}
		})
	}
	if s := (&InputError{Part: 2, Reason: "r"}).Error(); s != "client: message part 2 refused: r" {
		t.Fatal(s)
	}
}

// A refused message does not start the process.
func TestSessionSendPartsRefusedBeforeStart(t *testing.T) {
	s, _, argLog, _ := newFakeSession(t, SessionConfig{})
	if err := s.SendParts(context.Background(), []Part{{}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatal(err)
	}
	if s.Running() || len(starts(t, argLog)) != 0 {
		t.Fatal("a refused message started the process")
	}
	if err := s.SendParts(context.Background(), []Part{{Text: "one"}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "start", func() bool { return len(starts(t, argLog)) == 1 })
}
