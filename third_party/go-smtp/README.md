# go-smtp server

This directory contains the server files and license from [go-smtp v0.26.0](https://github.com/emersion/go-smtp/tree/v0.26.0), commit `eb903bcc09670a2b04a7b5f210c29c465289df1a`. Tripflare uses this local module until it can move back to an upstream release with equivalent fixes.

- `conn.go` captures the BDAT worker's result channel and transaction state before launching it. An aborted transaction can otherwise race with a subsequent transaction or session reset.
- `conn.go` rejects a final BDAT chunk when the stream ends before its declared length. The delivery backend receives an abort instead of a partial message.
- `data.go` reads the DATA terminator even when the message has reached the configured size limit. An additional message byte still exceeds that limit.

The SMTP integration tests cover these changes. Before removing the local replacement, verify that those tests pass against the proposed upstream release with `go test -race ./internal/smtpserver`.
