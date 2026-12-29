// Package api reaches the ypl server over HTTP.
//
// Every type here is the shape of a JSON body the server sends or takes, and
// none of them is the server's own. A field the server adds is ignored rather
// than refused, so a CLI older than the server it is talking to keeps working,
// and the two are free to move at their own pace. A field this client sends
// that the server does not take is refused, and that refusal carries the
// version the server reports.
//
// Nothing here handles a token. The *http.Client it is given adds the
// Authorization header and refreshes what is behind it.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Every request carries a deadline, because a server that accepts a connection
// and never answers would otherwise hold the command until it is killed.
const (
	// requestTimeout bounds a request whose caller set no deadline of its own,
	// reading its answer included. It outlasts the longest the server takes
	// over any other route this client calls, a playlist write's 25 seconds.
	requestTimeout = 30 * time.Second

	// doorAnswerWithin bounds a route whose answer waits on a read at the
	// server's yt-dlp door: a transcript, the watch history, and a cookie jar
	// the server keeps only once a history read with it answers. The server
	// holds such a read for 2 minutes waiting for its turn, then up to 3
	// minutes more for a caption read, so this outlasts that by a minute.
	doorAnswerWithin = 6 * time.Minute
)

// Client reaches one ypl server.
type Client struct {
	base string
	http *http.Client
}

// New is a client for the server at base, sending every request through
// httpClient. A trailing slash is dropped so a path is joined to it once.
func New(base string, httpClient *http.Client) *Client {
	return &Client{base: strings.TrimRight(base, "/"), http: httpClient}
}

// Refusal is an answer the server refused, carrying the code it refused with.
// The sentence is for a person and may change between versions; the code does
// not, so a caller branches on that.
type Refusal struct {
	Status int
	// Code is the server's own name for this refusal, and "" where the answer
	// was not one the server wrote — a proxy's error page, an identity
	// provider's redirect.
	Code string
	// Message is the server's sentence, and "" for the same reason.
	Message string
	// VideoIDs names the videos a refusal about particular videos is about.
	VideoIDs []string
	// ServerVersion is the release the server reports it was built from. It is
	// read only for a refusal coded CodeUnknownField, and is "" where it could
	// not be read.
	ServerVersion string
	// RetryAfter is when the server said to ask again, and 0 where it said
	// nothing.
	RetryAfter time.Duration
	// LaterPage marks a refusal of a page past a list's first.
	LaterPage bool
}

// CodeUnknownField is the server refusing a field of the body it was sent
// that its route does not take.
const CodeUnknownField = "unknown_field"

// CodeInvalidParameter is the server refusing a value in the query, such as a
// sort it does not know.
const CodeInvalidParameter = "invalid_parameter"

// The codes of a reference that names nothing the server holds.
const (
	// CodeNotFound is the server holding nothing under the name a path gave.
	CodeNotFound = "not_found"
	// CodeUnknownReference is a reference outside the path, such as a
	// playlist a filter names, that matches nothing the server holds.
	CodeUnknownReference = "unknown_reference"
)

// Version is the release a server reports it was built from.
type Version struct {
	Version string `json:"version"`
}

// Error is the server's own sentence, and the status where the answer carried
// none — a proxy's page or an identity provider's redirect.
func (r *Refusal) Error() string {
	if r.Message != "" {
		return r.Message
	}
	return fmt.Sprintf("the server answered %s", http.StatusText(r.Status))
}

// Unauthorized reports whether the server refused the token rather than the
// request, which is answered by logging in again and never by a different
// request.
func (r *Refusal) Unauthorized() bool { return r.Status == http.StatusUnauthorized }

// Mistyped reports whether the server refused a value the caller chose. The
// first page of a list took every such value, so a refusal of a later page is
// about the row it starts after, which the client chose.
func (r *Refusal) Mistyped() bool {
	return r.Code == CodeInvalidParameter && !r.LaterPage
}

// Get reads path into out.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	_, err := c.send(ctx, http.MethodGet, path, nil, nil, out)
	return err
}

// post sends body to path and returns what the server made. patch sends body
// to path and returns what it holds afterwards.
//
// Both are functions rather than methods, and both return the answer rather
// than filling a parameter, because a method cannot take a type parameter and
// an out parameter beside a body parameter is two adjacent `any` that the
// compiler lets a caller swap. A named type per slot does not close that, since
// every value satisfies `any` in either slot.
func post[T any](ctx context.Context, c *Client, path string, body any) (T, error) {
	var made T
	_, err := c.send(ctx, http.MethodPost, path, nil, body, &made)
	return made, err
}

func patch[T any](ctx context.Context, c *Client, path string, body any) (T, error) {
	var held T
	_, err := c.send(ctx, http.MethodPatch, path, nil, body, &held)
	return held, err
}

// Delete deletes path, which the server answers with no body.
func (c *Client) Delete(ctx context.Context, path string) error {
	_, err := c.send(ctx, http.MethodDelete, path, nil, nil, nil)
	return err
}

// send makes one request and decodes a 2xx body into out. A nil body sends
// none, and a nil out reads and discards the answer. header carries the fields
// a particular request needs beyond the ones every request sends. It returns
// the answer's own headers, for a caller that needs the ETag. A ctx with no
// deadline gets requestTimeout.
func (c *Client) send(ctx context.Context, method, path string, header http.Header, body, out any) (http.Header, error) {
	if _, bounded := ctx.Deadline(); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, requestTimeout)
		defer cancel()
	}
	var encoded []byte
	if body != nil {
		var err error
		if encoded, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("encode the request body: %w", err)
		}
	}
	resp, err := c.do(ctx, method, path, header, encoded)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		refusal := refusalFrom(resp)
		if refusal.Code == CodeUnknownField {
			refusal.ServerVersion = c.serverVersion(ctx)
		}
		return resp.Header, refusal
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.Header, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return resp.Header, fmt.Errorf("read the answer of the ypl server at %s: %w", c.base, err)
	}
	return resp.Header, nil
}

// do sends one request to the server.
func (c *Client) do(ctx context.Context, method, path string, header http.Header, encoded []byte) (*http.Response, error) {
	var reader io.Reader
	if encoded != nil {
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if encoded != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, values := range header {
		req.Header[name] = values
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach the ypl server at %s: %w", c.base, err)
	}
	return resp, nil
}

// maxRefusalBody bounds what is read from an answer that refused, many times
// the size of any refusal the server writes.
const maxRefusalBody = 8 << 10

// refusalFrom is resp as a Refusal, reading the server's envelope where the
// body is one. A body that is not — a proxy's HTML, an identity provider's
// redirect — still gives a Refusal carrying the status, since the status is the
// part a caller can always act on.
func refusalFrom(resp *http.Response) *Refusal {
	refusal := &Refusal{Status: resp.StatusCode}
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
		refusal.RetryAfter = time.Duration(seconds) * time.Second
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBody))
	var envelope struct {
		Message  string   `json:"message"`
		Code     string   `json:"code"`
		VideoIDs []string `json:"video_ids"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		refusal.Message, refusal.Code, refusal.VideoIDs = envelope.Message, envelope.Code, envelope.VideoIDs
	}
	return refusal
}

// serverVersion is the release the server reports it was built from, and ""
// where it could not be read.
func (c *Client) serverVersion(ctx context.Context) string {
	var reported Version
	if err := c.Get(ctx, "/api/v1/version", &reported); err != nil {
		return ""
	}
	return reported.Version
}

// query is path with every named parameter that has a value, in the order
// given. A parameter with no value is left off rather than sent empty, since
// the server reads an empty one as absent anyway and an absent one is what the
// caller meant.
func query(path string, pairs ...[2]string) string {
	values := url.Values{}
	for _, pair := range pairs {
		if pair[1] != "" {
			values.Set(pair[0], pair[1])
		}
	}
	if len(values) == 0 {
		return path
	}
	return path + "?" + values.Encode()
}

// ref is s as one segment of a path. A playlist is named by its title as well
// as its id, and a title holds spaces and punctuation.
func ref(s string) string { return url.PathEscape(s) }
