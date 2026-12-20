package client

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Part is one part of a user message: Text, an Image, or a File the CLI
// attaches. Exactly one field is set.
type Part struct {
	Text  string
	Image *Image
	// File is a path (relative to the work dir, or absolute) the CLI reads
	// and gives the model, as with @path in Claude Code: it is sent as
	// "@path" in the text and the content reaches the model as a Read
	// result. The path must not contain white space.
	File string
}

// How a message is laid out: images first, then one text block with every
// Text and "@file" in order, one per line. The CLI expands @path only in
// the message's last block, and only if that is text (verified on 2.1.352:
// text then image, or two text blocks with @path in the first, are sent
// unexpanded). So the order of images relative to text is not kept.

// Image is an image the model sees. MediaType may be empty: it is then
// detected from Data.
type Image struct {
	MediaType string
	Data      []byte
}

// Limits on one message, checked before anything is written. They follow
// the Anthropic API's limits for images.
const (
	MaxImageBytes   = 5 << 20  // per image, before base64
	MaxImages       = 20       // per message
	MaxMessageBytes = 30 << 20 // the whole message line
)

// ImageTypes are the media types the model takes.
var ImageTypes = []string{"image/jpeg", "image/png", "image/gif", "image/webp"}

// ErrInvalidInput: a message part was refused before sending; nothing was
// written. Test with errors.Is; *InputError says which part and why.
var ErrInvalidInput = errors.New("client: invalid message input")

// InputError is a refused message part.
type InputError struct {
	Part   int // index in the parts, -1 for the whole message
	Reason string
}

func (e *InputError) Error() string {
	if e.Part < 0 {
		return "client: message refused: " + e.Reason
	}
	return fmt.Sprintf("client: message part %d refused: %s", e.Part, e.Reason)
}

func (e *InputError) Is(target error) bool { return target == ErrInvalidInput }

// inputBlock is a stream-json content block of a user message.
type inputBlock struct {
	Type   string       `json:"type"`
	Text   string       `json:"text,omitempty"`
	Source *imageSource `json:"source,omitempty"`
}

type imageSource struct {
	Type      string `json:"type"` // base64
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// blocks checks parts against the limits and renders them (see Part for
// the layout).
func blocks(parts []Part) ([]inputBlock, string, error) {
	if len(parts) == 0 {
		return nil, "", &InputError{Part: -1, Reason: "no parts"}
	}
	var out []inputBlock
	var text []string
	var summary []string
	images, size := 0, 0
	for i, p := range parts {
		set := 0
		for _, ok := range []bool{p.Text != "", p.Image != nil, p.File != ""} {
			if ok {
				set++
			}
		}
		if set != 1 {
			return nil, "", &InputError{Part: i, Reason: "set exactly one of Text, Image, File"}
		}
		switch {
		case p.Text != "":
			text = append(text, p.Text)
			summary = append(summary, p.Text)
			size += len(p.Text)
		case p.File != "":
			if strings.ContainsFunc(p.File, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
				return nil, "", &InputError{Part: i, Reason: fmt.Sprintf("file path %q contains white space", p.File)}
			}
			text = append(text, "@"+p.File)
			summary = append(summary, "@"+p.File)
			size += len(p.File) + 1
		default:
			img := p.Image
			if len(img.Data) == 0 {
				return nil, "", &InputError{Part: i, Reason: "empty image"}
			}
			if len(img.Data) > MaxImageBytes {
				return nil, "", &InputError{Part: i, Reason: fmt.Sprintf("image is %d bytes, the limit is %d", len(img.Data), MaxImageBytes)}
			}
			mt := img.MediaType
			if mt == "" {
				mt = http.DetectContentType(img.Data)
			}
			if !slices.Contains(ImageTypes, mt) {
				return nil, "", &InputError{Part: i, Reason: fmt.Sprintf("image type %q is not one of %s", mt, strings.Join(ImageTypes, ", "))}
			}
			if images++; images > MaxImages {
				return nil, "", &InputError{Part: i, Reason: fmt.Sprintf("more than %d images", MaxImages)}
			}
			data := base64.StdEncoding.EncodeToString(img.Data)
			out = append(out, inputBlock{Type: "image", Source: &imageSource{Type: "base64", MediaType: mt, Data: data}})
			summary = append(summary, fmt.Sprintf("[image %s, %d bytes]", mt, len(img.Data)))
			size += len(data)
		}
	}
	if len(text) > 0 {
		out = append(out, inputBlock{Type: "text", Text: strings.Join(text, "\n")})
	}
	if size > MaxMessageBytes {
		return nil, "", &InputError{Part: -1, Reason: fmt.Sprintf("message is %d bytes, the limit is %d", size, MaxMessageBytes)}
	}
	return out, strings.Join(summary, " "), nil
}

// SendParts is Send for a message with images and file references. Parts
// are checked first: a refused part returns an *InputError and nothing is
// sent. EventSent.Text is a summary (text, @files, [image ...]).
func (c *Client) SendParts(ctx context.Context, parts []Part) error {
	bs, summary, err := blocks(parts)
	if err != nil {
		return err
	}
	return c.sendContent(ctx, bs, summary, nil, "")
}
