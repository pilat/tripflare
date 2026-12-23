package smtpserver

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // Register charset conversion for mail headers and bodies.
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"github.com/pilat/tripflare/internal/store"
)

const (
	maxHeaderBytes  = 32 << 10
	maxHTMLBytes    = 4 * store.MaxBodyBytes
	maxParts        = 64
	maxDepth        = 8
	truncatedMarker = "\n\n[Message text truncated]"
)

var errMIMELimit = errors.New("MIME structure exceeds limit")

type preview struct {
	plain string
	html  string
	parts int
}

func parseMessage(raw []byte, envelopeFrom string) (store.MailMessage, error) {
	entity, err := message.ReadWithOptions(bytes.NewReader(raw), &message.ReadOptions{MaxHeaderBytes: maxHeaderBytes})
	if err != nil && !unknownEncoding(err) {
		return store.MailMessage{}, fmt.Errorf("read message header: %w", err)
	}

	header := mail.Header{Header: entity.Header}

	from := envelopeFrom
	if addrs, err := header.AddressList("From"); err == nil && len(addrs) > 0 {
		from = addrs[0].Address
	}

	subject, _ := header.Subject() // The decoder returns the original text for unknown charsets.

	var body preview
	if err == nil {
		if err := body.read(entity, 0); err != nil {
			return store.MailMessage{}, err
		}
	}

	return store.MailMessage{
		From:    boundedHeader(from, store.MaxFromBytes),
		Subject: boundedHeader(subject, store.MaxSubjectBytes),
		Body:    body.text(),
	}, nil
}

func (p *preview) read(part *message.Entity, depth int) error {
	p.parts++
	if depth > maxDepth || p.parts > maxParts {
		return errMIMELimit
	}

	mediaType, params, err := part.Header.ContentType()
	if err != nil {
		return fmt.Errorf("read MIME content type: %w", err)
	}

	if _, named := params["name"]; named || !inlineBody(part.Header) {
		return nil
	}

	if reader := part.MultipartReader(); reader != nil {
		if boundary := params["boundary"]; boundary == "" || len(boundary) > 70 {
			return errors.New("invalid MIME boundary")
		}

		return p.readMultipart(reader, depth+1)
	}

	return p.readLeaf(mediaType, part.Body)
}

func (p *preview) readLeaf(mediaType string, reader io.Reader) error {
	switch mediaType {
	case "text/plain":
		plain, err := io.ReadAll(io.LimitReader(reader, store.MaxBodyBytes+1))
		if err != nil {
			return fmt.Errorf("read plain message: %w", err)
		}

		p.plain = boundedBody(string(plain), len(plain) > store.MaxBodyBytes)
	case "text/html":
		if p.html != "" {
			return nil
		}

		markup, err := io.ReadAll(io.LimitReader(reader, maxHTMLBytes+1))
		if err != nil {
			return fmt.Errorf("read HTML message: %w", err)
		}

		p.html = htmlText(markup[:min(len(markup), maxHTMLBytes)], len(markup) > maxHTMLBytes)
	}

	return nil
}

func (p *preview) readMultipart(reader message.MultipartReader, depth int) error {
	defer reader.Close()

	for p.plain == "" {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}

		if unknownEncoding(err) {
			p.parts++
			if p.parts > maxParts {
				return errMIMELimit
			}

			continue
		}

		if err != nil {
			return fmt.Errorf("read MIME part: %w", err)
		}

		if err := p.read(part, depth); err != nil {
			return err
		}
	}

	return nil
}

func (p *preview) text() string {
	if p.plain != "" {
		return p.plain
	}

	return p.html
}

func inlineBody(header message.Header) bool {
	if header.Get("Content-Disposition") == "" {
		return true
	}

	disposition, params, err := header.ContentDisposition()

	_, named := params["filename"]

	return err == nil && disposition == "inline" && !named
}

func unknownEncoding(err error) bool {
	return message.IsUnknownCharset(err) || message.IsUnknownEncoding(err)
}

func boundedHeader(header string, limit int) string {
	header = strings.ToValidUTF8(header, "\uFFFD")
	header = strings.Join(strings.FieldsFunc(header, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}), " ")

	return utf8Prefix(header, limit)
}

func boundedBody(body string, truncated bool) string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\x00", "")
	body = strings.ToValidUTF8(body, "\uFFFD")
	body = strings.TrimSpace(body)

	if truncated || len(body) > store.MaxBodyBytes {
		return utf8Prefix(body, store.MaxBodyBytes-len(truncatedMarker)) + truncatedMarker
	}

	return body
}

func utf8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}

	for !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}

	return s[:maxBytes]
}

func htmlText(markup []byte, truncated bool) string {
	var body strings.Builder

	var hidden atom.Atom

	tokens := html.NewTokenizer(bytes.NewReader(markup))

	// Only consume text tokens. Attributes never become part of the preview.
	for body.Len() <= store.MaxBodyBytes {
		tokenType := tokens.Next()
		if tokenType == html.ErrorToken {
			return boundedBody(body.String(), truncated)
		}

		token := tokens.Token()
		switch {
		case hidden != 0:
			if tokenType == html.EndTagToken && token.DataAtom == hidden {
				hidden = 0
			}
		case tokenType == html.StartTagToken && hiddenElement(token.DataAtom):
			hidden = token.DataAtom
		case tokenType == html.TextToken:
			body.WriteString(token.Data)
		case blockElement(token.DataAtom):
			body.WriteByte('\n')
		}
	}

	return boundedBody(body.String(), true)
}

func hiddenElement(tag atom.Atom) bool {
	switch tag {
	case atom.Head, atom.Iframe, atom.Math, atom.Noscript, atom.Object, atom.Script,
		atom.Style, atom.Svg, atom.Template, atom.Title:
		return true
	default:
		return false
	}
}

func blockElement(tag atom.Atom) bool {
	switch tag {
	case atom.Address, atom.Article, atom.Blockquote, atom.Br, atom.Div, atom.H1, atom.H2, atom.H3,
		atom.H4, atom.H5, atom.H6, atom.Hr, atom.Li, atom.P, atom.Pre, atom.Section, atom.Tr:
		return true
	default:
		return false
	}
}
