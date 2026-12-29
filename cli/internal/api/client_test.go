package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// answering is a client talking to a server that answers every request with
// status and body.
func answering(t *testing.T, status int, body string) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return New(server.URL, server.Client())
}

// deadlineRecorder answers nothing and keeps the time each request was given.
type deadlineRecorder struct{ remaining time.Duration }

func (d *deadlineRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	d.remaining = 0
	if deadline, ok := req.Context().Deadline(); ok {
		d.remaining = time.Until(deadline)
	}
	return nil, errors.New("no answer")
}

// A server that accepts a connection and never answers ends the command rather
// than holding it, and a route that waits at the server's door is given longer.
func TestEveryRequestCarriesADeadline(t *testing.T) {
	recorder := &deadlineRecorder{}
	client := New("http://ypl.example", &http.Client{Transport: recorder})
	short, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	for _, c := range []struct {
		name string
		call func() error
		want time.Duration
	}{
		{"a plain read", func() error { _, err := client.ListPlaylists(context.Background()); return err }, requestTimeout},
		{"a caller's own deadline", func() error { _, err := client.ListPlaylists(short); return err }, time.Second},
		{"a transcript", func() error { _, err := client.ReadTranscript(context.Background(), "abc", ""); return err }, doorAnswerWithin},
		{"the watch history", func() error { _, err := client.History(context.Background(), 5); return err }, doorAnswerWithin},
		{"a cookie jar", func() error { _, err := client.SetSession(context.Background(), "jar"); return err }, doorAnswerWithin},
	} {
		if err := c.call(); err == nil {
			t.Errorf("%s: want the transport's error", c.name)
		}
		if recorder.remaining > c.want || recorder.remaining < c.want/2 {
			t.Errorf("%s was given %s, want about %s", c.name, recorder.remaining, c.want)
		}
	}
}

// This is what the package exists for: a CLI older than the server it is
// talking to keeps working, so the two can move at their own pace.
func TestAFieldTheServerAddsIsIgnoredRatherThanRefused(t *testing.T) {
	body := `[{"id": "PLA", "title": "Alpha", "description": "", "privacy": "private",
		"item_count": 1, "unavailable_count": 0, "enriched_count": 0,
		"something_added_later": {"nested": [1, 2, 3]}}]`
	client := answering(t, http.StatusOK, body)

	playlists, err := client.ListPlaylists(context.Background())
	if err != nil {
		t.Fatalf("list playlists: %v", err)
	}
	if len(playlists) != 1 || playlists[0].ID != "PLA" {
		t.Fatalf("playlists = %+v", playlists)
	}
}

// The code is what a caller branches on, since the sentence is for a person and
// may be reworded.
func TestARefusalCarriesTheServersCodeAndSentence(t *testing.T) {
	client := answering(t, http.StatusNotFound, `{"message": "playlist nope not found", "code": "not_found"}`)

	_, err := client.GetPlaylist(context.Background(), "nope")
	var refusal *Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want a Refusal", err)
	}
	switch {
	case refusal.Status != http.StatusNotFound:
		t.Errorf("status = %d, want 404", refusal.Status)
	case refusal.Code != "not_found":
		t.Errorf("code = %q, want not_found", refusal.Code)
	case refusal.Error() != "playlist nope not found":
		t.Errorf("sentence = %q, want the server's own", refusal.Error())
	}
}

// A refusal about particular videos names them, so a caller can say which of
// the ones it sent were the problem.
func TestARefusalAboutVideosNamesThem(t *testing.T) {
	body := `{"message": "YouTube has no public video for a, b", "code": "video_unavailable", "video_ids": ["a", "b"]}`
	client := answering(t, http.StatusUnprocessableEntity, body)

	_, err := client.GetVideo(context.Background(), "a")
	var refusal *Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want a Refusal", err)
	}
	if len(refusal.VideoIDs) != 2 || refusal.VideoIDs[0] != "a" {
		t.Fatalf("video ids = %v, want a and b", refusal.VideoIDs)
	}
}

// A proxy's error page or an identity provider's redirect is not the server's
// envelope, and the status is still something a caller can act on.
func TestAnAnswerThatIsNotAnEnvelopeStillCarriesItsStatus(t *testing.T) {
	client := answering(t, http.StatusBadGateway, "<html>502 Bad Gateway</html>")

	_, err := client.ListPlaylists(context.Background())
	var refusal *Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want a Refusal", err)
	}
	switch {
	case refusal.Status != http.StatusBadGateway:
		t.Errorf("status = %d, want 502", refusal.Status)
	case refusal.Code != "":
		t.Errorf("code = %q, want none for an answer the server did not write", refusal.Code)
	case refusal.Error() == "":
		t.Error("a refusal with no envelope produced no sentence at all")
	}
}

// A token the server will not take is answered by logging in again, never by a
// different request, so it is the one status a caller has to tell apart.
func TestARefusalKnowsWhetherItWasTheToken(t *testing.T) {
	refused := answering(t, http.StatusUnauthorized, `{"message": "no token", "code": "missing_token"}`)
	_, err := refused.ListPlaylists(context.Background())
	var refusal *Refusal
	if !errors.As(err, &refusal) || !refusal.Unauthorized() {
		t.Fatalf("err = %v, want a refusal that knows it was the token", err)
	}

	other := answering(t, http.StatusNotFound, `{"message": "nothing there", "code": "not_found"}`)
	_, err = other.ListPlaylists(context.Background())
	if errors.As(err, &refusal) && refusal.Unauthorized() {
		t.Error("a 404 reported itself as a rejected token")
	}
}

// A parameter with no value is left off rather than sent empty, since the
// server reads an empty one as absent and an absent one is what was meant.
func TestQueryLeavesOffWhatWasNotAskedFor(t *testing.T) {
	for _, c := range []struct {
		pairs []([2]string)
		want  string
	}{
		{nil, "/v"},
		{[][2]string{{"a", ""}}, "/v"},
		{[][2]string{{"a", "1"}, {"b", ""}}, "/v?a=1"},
		{[][2]string{{"a", "1"}, {"b", "2"}}, "/v?a=1&b=2"},
		{[][2]string{{"a", "one two"}}, "/v?a=one+two"},
	} {
		if got := query("/v", c.pairs...); got != c.want {
			t.Errorf("query(%v) = %q, want %q", c.pairs, got, c.want)
		}
	}
}

// A stored value that never reaches the server cannot be read back, and the
// only sign is a request that quietly asks for something else.
// The filter reaches the server on every page, whether the server answers the
// library whole or a page at a time, and a paged answer is followed to its end.
func TestTheFilterBecomesTheServersOwnParametersOnEveryPage(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("starting_after") == "" {
			_, _ = w.Write([]byte(`{"data": [{"id": "a"}], "has_more": true}`))
			return
		}
		_, _ = w.Write([]byte(`{"data": [{"id": "b"}], "has_more": false}`))
	}))
	t.Cleanup(server.Close)

	bound := int64(60)
	filter := VideoFilter{Playlist: "alpha", Artist: "moby", MinSeconds: &bound, Sort: "longest"}
	videos, err := New(server.URL, server.Client()).ListVideos(context.Background(), filter)
	if err != nil || len(videos) != 2 || videos[0].ID != "a" || videos[1].ID != "b" {
		t.Fatalf("videos = %+v, %v, want a then b, the second page followed", videos, err)
	}
	want := []string{
		"artist=moby&min_seconds=60&playlist=alpha&sort=longest",
		"artist=moby&min_seconds=60&playlist=alpha&sort=longest&starting_after=a",
	}
	if !slices.Equal(asked, want) {
		t.Fatalf("asked %q, want %q", asked, want)
	}
}
