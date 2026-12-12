package mime

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"mime"
	"strconv"
	"strings"

	"github.com/emersion/go-message/textproto"
)

// WithoutAttachments removes the payloads at the given MIME paths while
// preserving the original part headers, encodings and numbering for IMAP.
func WithoutAttachments(raw []byte, omit map[string]int64) ([]byte, error) {
	r := bufio.NewReader(bytes.NewReader(raw))
	h, err := textproto.ReadHeader(r)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := textproto.WriteHeader(&out, h); err != nil {
		return nil, err
	}
	if err := copyDisplayBody(&out, h, r, "", omit, 0); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func copyDisplayBody(dst io.Writer, h textproto.Header, src io.Reader, path string, omit map[string]int64, depth int) error {
	if depth > maxPartDepth {
		return errors.New("mime: excessive nesting")
	}
	media, params, _ := mime.ParseMediaType(h.Get("Content-Type"))
	if !strings.HasPrefix(media, "multipart/") {
		if path == "" {
			path = "1"
		}
		if _, skip := omit[path]; skip {
			return nil
		}
		_, err := io.Copy(dst, src)
		return err
	}
	reader := textproto.NewMultipartReader(src, params["boundary"])
	writer := textproto.NewMultipartWriter(dst)
	if err := writer.SetBoundary(params["boundary"]); err != nil {
		return err
	}
	for i := 1; ; i++ {
		part, err := reader.NextPart()
		if err == io.EOF {
			return writer.Close()
		}
		if err != nil {
			return err
		}
		child, err := writer.CreatePart(part.Header)
		if err != nil {
			return err
		}
		childPath := strconv.Itoa(i)
		if path != "" {
			childPath = path + "." + childPath
		}
		if err := copyDisplayBody(child, part.Header, part, childPath, omit, depth+1); err != nil {
			return err
		}
	}
}
