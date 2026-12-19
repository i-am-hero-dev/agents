package agent

import (
	"errors"
	"fmt"
)

// Part is one part of a message: Text, an Image, or a File reference the
// agent reads itself. Exactly one field is set. It round-trips through JSON
// (Image.Data as base64).
type Part struct {
	Text  string `json:"text,omitempty"`
	Image *Image `json:"image,omitempty"`
	// File is a path, relative to the session's work dir or absolute.
	File string `json:"file,omitempty"`
}

// Image is an image the model sees. An empty MediaType is detected.
type Image struct {
	MediaType string `json:"media_type,omitempty"`
	Data      []byte `json:"data"`
}

// ErrInvalidInput: a message was refused before anything was sent (a part
// with no or two fields, an image too big or of a type the model does not
// take, too many images, a message too large). errors.Is works on the
// *InputError a session returns.
var ErrInvalidInput = errors.New("agent: invalid message input")

// InputError says which part was refused and why.
type InputError struct {
	Part   int // index in the parts, -1 for the whole message
	Reason string
}

func (e *InputError) Error() string {
	if e.Part < 0 {
		return "agent: message refused: " + e.Reason
	}
	return fmt.Sprintf("agent: message part %d refused: %s", e.Part, e.Reason)
}

func (e *InputError) Is(target error) bool { return target == ErrInvalidInput }
