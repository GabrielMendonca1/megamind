package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// A route of the local API is a function that returns what to answer: nil is
// 204, any other value 200 with its JSON. answer writes it, and turns an error
// into the status and code its route gives it.

type routeFunc func(*http.Request) (any, error)

// withStatus is an answer with another status than 200.
type withStatus struct {
	status int
	v      any
}

// refused is an error that knows its answer. Without a cause the answer has no
// message.
type refused struct {
	status int
	code   string
	cause  error
}

func (e refused) Error() string {
	if e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func badRequest(cause error) error { return refused{400, "invalid_request", cause} }

// refusal is the answer to one error of the engine, or to any (err nil).
type refusal struct {
	err    error
	status int
	code   string
	// quiet leaves the error's text out of the answer.
	quiet bool
}

func on(err error, status int, code string) refusal {
	return refusal{err: err, status: status, code: code}
}

// or is the answer to every other error: the last of a route.
func or(status int, code string) refusal { return on(nil, status, code) }

func (r refusal) quietly() refusal { r.quiet = true; return r }

// answer writes the outcome of a route. An error no refusal names is a 503
// that says nothing about it.
func answer(w http.ResponseWriter, out any, err error, refusals ...refusal) {
	var own refused
	switch {
	case errors.As(err, &own):
		fail(w, own.status, own.code, own.cause)
	case err != nil:
		for _, r := range refusals {
			if r.err != nil && !errors.Is(err, r.err) {
				continue
			}
			if r.quiet {
				err = nil
			}
			fail(w, r.status, r.code, err)
			return
		}
		fail(w, 503, "unavailable", nil)
	case out == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		if s, ok := out.(withStatus); ok {
			writeJSON(w, s.status, s.v)
			return
		}
		writeJSON(w, 200, out)
	}
}

// ask is a route that reads no body.
func ask(f routeFunc, refusals ...refusal) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out, err := f(r)
		answer(w, out, err, refusals...)
	}
}

type bodyReader func(http.ResponseWriter, *http.Request, any) error

// tell is a route that reads its JSON body with read.
func tell[In any](read bodyReader, f func(*http.Request, In) (any, error), refusals ...refusal) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in In
		if err := read(w, r, &in); err != nil {
			answer(w, nil, err)
			return
		}
		out, err := f(r, in)
		answer(w, out, err, refusals...)
	}
}

// looseBody takes up to 64 KiB, and no body at all.
func looseBody(_ http.ResponseWriter, r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badRequest(err)
	}
	return nil
}

// sessionBody requires an object and EOF; allow up to six JSON bytes per
// UTF-16 code unit for transcript results.
func sessionBody(w http.ResponseWriter, r *http.Request, out any) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 320<<10))
	var raw json.RawMessage
	if err := d.Decode(&raw); err != nil || len(raw) == 0 || raw[0] != '{' || d.Decode(new(any)) != io.EOF {
		return badRequest(nil)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if dec.Decode(out) != nil {
		return badRequest(nil)
	}
	return nil
}

// limited bounds a route that waits for a server.
func limited(d time.Duration, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), d)
		defer cancel()
		next(w, r.WithContext(ctx))
	}
}
