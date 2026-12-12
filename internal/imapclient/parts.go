package imapclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"
)

// FetchBodyParts returns a MIME document for display and the transfer sizes
// of omitted parts. A nil size map denotes an unmodified original message.
func (c *Client) FetchBodyParts(ctx context.Context, uid uint32) ([]byte, map[string]int64, error) {
	var structure imap.BodyStructure
	set := imap.UIDSetNum(imap.UID(uid))
	// Some servers omit extensions. BODY still gives us the MIME tree and
	// transfer sizes without downloading ordinary attachments.
	for _, extended := range []bool{true, false} {
		err := c.doLimit(ctx, maxHeaderBytes, func() error {
			rows, err := c.c.Fetch(set, &imap.FetchOptions{BodyStructure: &imap.FetchItemBodyStructure{Extended: extended}}).Collect()
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.UID == imap.UID(uid) {
					structure = row.BodyStructure
				}
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		if structure != nil {
			break
		}
	}
	if structure == nil {
		return nil, nil, errors.New("imapclient: missing BODYSTRUCTURE")
	}
	sizes := map[string]int64{}
	sections := []*imap.FetchItemBodySection{}
	structure.Walk(func(path []int, part imap.BodyStructure) bool {
		leaf, ok := part.(*imap.BodyStructureSinglePart)
		if !ok {
			return true
		}
		disposition := ""
		if d := leaf.Disposition(); d != nil {
			disposition = strings.ToLower(d.Value)
		}
		media := leaf.MediaType()
		inline := strings.HasPrefix(media, "image/") && (leaf.ID != "" || disposition == "inline")
		body := (media == "text/plain" || media == "text/html") && leaf.Filename() == "" && disposition != "attachment"
		if !inline && !body {
			sizes[partPath(path)] = int64(leaf.Size)
			return false
		}
		sections = append(sections, &imap.FetchItemBodySection{Part: append([]int(nil), path...), Peek: true})
		return false
	})
	if len(sizes) == 0 {
		raw, err := c.FetchRaw(ctx, uid)
		return raw, nil, err
	}
	data := map[string][]byte{}
	if len(sections) > 0 {
		err := c.doLimit(ctx, maxMessageBytes, func() error {
			rows, err := c.c.Fetch(set, &imap.FetchOptions{BodySection: sections}).Collect()
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.UID != imap.UID(uid) {
					continue
				}
				for _, part := range row.BodySection {
					if part.Section != nil {
						data[partPath(part.Section.Part)] = part.Bytes
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		for _, section := range sections {
			if _, ok := data[partPath(section.Part)]; !ok {
				return nil, nil, errors.New("imapclient: incomplete body sections")
			}
		}
	}
	var buf bytes.Buffer
	writeDisplayPart(&buf, structure, nil, data)
	return buf.Bytes(), sizes, nil
}

func partPath(path []int) string {
	if len(path) == 0 {
		return "1"
	}
	parts := make([]string, len(path))
	for i, n := range path {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ".")
}

// Mirror the original nesting so attachment paths still address the server.
func writeDisplayPart(buf *bytes.Buffer, part imap.BodyStructure, path []int, data map[string][]byte) {
	switch item := part.(type) {
	case *imap.BodyStructureMultiPart:
		boundary := multipart.NewWriter(io.Discard).Boundary()
		fmt.Fprintf(buf, "Content-Type: %s\r\n\r\n", mime.FormatMediaType(item.MediaType(), map[string]string{"boundary": boundary}))
		for i, child := range item.Children {
			fmt.Fprintf(buf, "--%s\r\n", boundary)
			writeDisplayPart(buf, child, append(path, i+1), data)
			buf.WriteString("\r\n")
		}
		fmt.Fprintf(buf, "--%s--\r\n", boundary)
	case *imap.BodyStructureSinglePart:
		fmt.Fprintf(buf, "Content-Type: %s\r\n", mime.FormatMediaType(item.MediaType(), item.Params))
		if d := item.Disposition(); d != nil {
			fmt.Fprintf(buf, "Content-Disposition: %s\r\n", mime.FormatMediaType(d.Value, d.Params))
		}
		if item.ID != "" {
			fmt.Fprintf(buf, "Content-ID: %s\r\n", strings.NewReplacer("\r", "", "\n", "").Replace(item.ID))
		}
		if item.Encoding != "" {
			fmt.Fprintf(buf, "Content-Transfer-Encoding: %s\r\n", mime.FormatMediaType(item.Encoding, nil))
		}
		buf.WriteString("\r\n")
		buf.Write(data[partPath(path)])
	}
}

// FetchAttachment returns a standalone MIME entity for the requested part.
func (c *Client) FetchAttachment(ctx context.Context, uid uint32, path string) ([]byte, error) {
	var numbers []int
	for _, value := range strings.Split(path, ".") {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return nil, errors.New("invalid attachment part")
		}
		numbers = append(numbers, n)
	}
	header, err := c.fetchSection(ctx, uid, imap.FetchItemBodySection{Part: numbers, Specifier: imap.PartSpecifierMIME, Peek: true})
	if err != nil {
		return nil, err
	}
	body, err := c.fetchSection(ctx, uid, imap.FetchItemBodySection{Part: numbers, Peek: true})
	if err != nil {
		return nil, err
	}
	return append(append(bytes.TrimRight(header, "\r\n"), "\r\n\r\n"...), body...), nil
}
