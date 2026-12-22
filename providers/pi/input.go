package pi

import (
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/i-am-hero-dev/agents/agent"
)

// maxImage is the largest image taken.
const maxImage = 5 << 20

type image struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

// convert maps message parts to Pi's prompt: one text and its images.
func convert(parts []agent.Part) (string, []image, error) {
	if len(parts) == 0 {
		return "", nil, &agent.InputError{Part: -1, Reason: "empty message"}
	}
	var text []string
	var images []image
	for i, p := range parts {
		switch {
		case p.Text != "" && p.Image == nil && p.File == "":
			text = append(text, p.Text)
		case p.Image != nil && p.Text == "" && p.File == "":
			mime := http.DetectContentType(p.Image.Data)
			switch mime {
			case "image/jpeg", "image/png", "image/webp", "image/gif":
			default:
				return "", nil, &agent.InputError{Part: i, Reason: "unsupported image type"}
			}
			if p.Image.MediaType != "" && p.Image.MediaType != mime {
				return "", nil, &agent.InputError{Part: i, Reason: "the image is " + mime + ", not " + p.Image.MediaType}
			}
			if len(p.Image.Data) > maxImage {
				return "", nil, &agent.InputError{Part: i, Reason: "image too big"}
			}
			images = append(images, image{"image", base64.StdEncoding.EncodeToString(p.Image.Data), mime})
		case p.File != "" && p.Text == "" && p.Image == nil:
			return "", nil, &agent.InputError{Part: i, Reason: "Pi takes no file references over RPC"}
		default:
			return "", nil, &agent.InputError{Part: i, Reason: "a part has exactly one of text, image and file"}
		}
	}
	return strings.Join(text, "\n"), images, nil
}
