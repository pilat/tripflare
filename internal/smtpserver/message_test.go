package smtpserver

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/pilat/tripflare/internal/store"
)

func TestMIMEPreview(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want store.MailMessage
	}{
		{
			name: "decoded subject and body",
			raw: "From: Display <header@example.org>\r\nSubject: =?ISO-8859-1?Q?caf=E9?=\r\n" +
				"Content-Type: text/plain; charset=ISO-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n" +
				"\r\ncaf=E9\r\n",
			want: store.MailMessage{From: "header@example.org", Subject: "café", Body: "café"},
		},
		{
			name: "plain alternative chosen over HTML",
			raw: "Content-Type: multipart/alternative; boundary=alt\r\n\r\n" +
				"--alt\r\nContent-Type: text/html\r\n\r\n<p>HTML</p>\r\n" +
				"--alt\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\ncGxhaW4=\r\n--alt--\r\n",
			want: store.MailMessage{From: "fallback@example.org", Body: "plain"},
		},
		{
			name: "HTML has no active or remote elements",
			raw: "Content-Type: text/html\r\n\r\n" +
				`<img src="https://image.example/a"><script>alert(1)</script><style>body{color:red}</style>` +
				`<p><a href="https://link.example/">View &amp; read</a><br>next line</p>`,
			want: store.MailMessage{From: "fallback@example.org", Body: "View & read\nnext line"},
		},
		{
			name: "attachments and forwarded mail skipped",
			raw: "Content-Type: multipart/mixed; boundary=mix\r\n\r\n" +
				"--mix\r\nContent-Type: text/plain\r\nContent-Disposition: attachment\r\n\r\nfirst file\r\n" +
				"--mix\r\nContent-Type: text/plain; name=second.txt\r\n\r\nsecond file\r\n" +
				"--mix\r\nContent-Type: text/plain\r\nContent-Disposition: inline; filename=third.txt\r\n\r\nthird file\r\n" +
				"--mix\r\nContent-Type: message/rfc822\r\n\r\nFrom: other@example.org\r\n\r\nforwarded text\r\n" +
				"--mix\r\nContent-Type: multipart/alternative; boundary=alt\r\n\r\n" +
				"--alt\r\nContent-Type: text/html\r\n\r\n<p>visible text</p>\r\n--alt--\r\n--mix--\r\n",
			want: store.MailMessage{From: "fallback@example.org", Body: "visible text"},
		},
		{
			name: "unknown encoding skipped",
			raw: "Content-Type: multipart/alternative; boundary=alt\r\n\r\n" +
				"--alt\r\nContent-Transfer-Encoding: unknown\r\n\r\nunknown encoding\r\n" +
				"--alt\r\nContent-Type: text/html\r\n\r\n<p>visible text</p>\r\n--alt--\r\n",
			want: store.MailMessage{From: "fallback@example.org", Body: "visible text"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := parseMessage([]byte(tc.raw), "fallback@example.org")
			require.NoError(t, err)
			require.Equal(t, tc.want, msg)
		})
	}
}

func TestMIMEPreviewLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "plain text",
			raw:  "Subject: " + strings.Repeat("é", store.MaxSubjectBytes) + "\r\n\r\n" + strings.Repeat("é", store.MaxBodyBytes),
		},
		{
			name: "HTML",
			raw:  "Content-Type: text/html\r\n\r\n<p>" + strings.Repeat("é", maxHTMLBytes) + "</p>",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := strings.Repeat("é", store.MaxFromBytes)
			msg, err := parseMessage([]byte(tc.raw), sender)
			require.NoError(t, err)
			require.LessOrEqual(t, len(msg.From), store.MaxFromBytes)
			require.LessOrEqual(t, len(msg.Subject), store.MaxSubjectBytes)
			require.LessOrEqual(t, len(msg.Body), store.MaxBodyBytes)
			require.True(t, utf8.ValidString(msg.Body))
			require.True(t, strings.HasSuffix(msg.Body, truncatedMarker))
		})
	}
}

func TestMIMEStructureLimits(t *testing.T) {
	part := "--b\r\nContent-Type: application/octet-stream\r\n\r\nempty\r\n"
	tooManyParts := "Content-Type: multipart/mixed; boundary=b\r\n\r\n" + strings.Repeat(part, maxParts) + "--b--\r\n"
	_, err := parseMessage([]byte(tooManyParts), "")
	require.ErrorIs(t, err, errMIMELimit)

	nested := "Content-Type: text/plain\r\n\r\nbody\r\n"
	for i := range maxDepth + 1 {
		nested = fmt.Sprintf(
			"Content-Type: multipart/mixed; boundary=part%d\r\n\r\n--part%d\r\n%s\r\n--part%d--\r\n",
			i,
			i,
			nested,
			i,
		)
	}

	_, err = parseMessage([]byte(nested), "")
	require.ErrorIs(t, err, errMIMELimit)

	_, err = parseMessage([]byte("Subject: "+strings.Repeat("a", maxHeaderBytes)+"\r\n\r\nbody\r\n"), "")
	require.Error(t, err)
}
