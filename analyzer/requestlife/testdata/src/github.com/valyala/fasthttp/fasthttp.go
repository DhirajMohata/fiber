// Package fasthttp is the part of github.com/valyala/fasthttp the tests use.
package fasthttp

import "net"

type HijackHandler func(c net.Conn)

type RequestHeader struct {
	raw []byte
}

// Peek returns a view of the header buffer, as fasthttp's does.
func (h *RequestHeader) Peek(key string) []byte { return h.raw }

type Request struct {
	Header RequestHeader
}
