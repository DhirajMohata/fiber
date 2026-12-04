// Package fasthttp is the part of github.com/valyala/fasthttp the tests use.
package fasthttp

type RequestHeader struct {
	raw []byte
}

// Peek returns a view of the header buffer, as fasthttp's does.
func (h *RequestHeader) Peek(key string) []byte { return h.raw }

func (h *RequestHeader) ContentLength() int { return len(h.raw) }

type Request struct {
	Header RequestHeader
	body   []byte
}

func (r *Request) Body() []byte { return r.body }

type RequestCtx struct {
	Request Request
}
