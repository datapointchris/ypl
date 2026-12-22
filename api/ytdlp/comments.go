package ytdlp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// MostTopComments is the most comments a read of a video's comments returns.
// YouTube serves them about 20 to a request.
const MostTopComments = 100

// LongestCommentsRead is the longest that a person's or a service's read of a
// video's comments holds its caller: MostWait for a turn, videoLimit for the
// read, and then waitDelay for yt-dlp's output to close.
const LongestCommentsRead = MostWait + videoLimit + waitDelay

// Comment is one top-level comment on a video, in plain text. AuthorChannelID
// is "" where YouTube names no channel. PublishedAbout is an estimate, since
// YouTube shows a comment's age, such as "2 months ago", rather than its date.
// It is zero where YouTube shows none.
type Comment struct {
	ID              string
	Author          string
	AuthorChannelID string
	Text            string
	LikeCount       int64
	PublishedAbout  time.Time
}

// Comments is a read of a video's top-level comments, most relevant first.
// Disabled is a video whose comments are turned off.
type Comments struct {
	VideoID  string
	Disabled bool
	Comments []Comment
}

// Comments reads up to MostTopComments of the video id's top-level comments
// for class. It reads no replies, because each comment's are a request of
// their own.
func (d *Door) Comments(ctx context.Context, class Class, id string) (Comments, error) {
	if !videoID.MatchString(id) {
		return Comments{}, fmt.Errorf("read the comments of %q: not a YouTube video id", id)
	}
	read, err := through(ctx, d, readTerms{class: class, subject: id, limit: videoLimit}, func(ctx context.Context) (Comments, error) {
		output, err := d.binary.run(ctx, "", arguments(d.binary.sleeps, id, MostTopComments), refusal)
		if err != nil {
			return Comments{}, err
		}
		read, err := decodeComments(output)
		if err == nil && read.VideoID != id {
			err = fmt.Errorf("yt-dlp answered with video %q", read.VideoID)
		}
		return read, err
	})
	if err != nil {
		return Comments{}, fmt.Errorf("read the comments of %s: %w", id, err)
	}
	return read, nil
}

// decodeComments is the top-level comments in yt-dlp's JSON for a video. yt-dlp
// writes null for a video whose comments are off, and an empty list for one
// that holds none.
func decodeComments(output []byte) (Comments, error) {
	var video struct {
		ID       string `json:"id"`
		Comments *[]struct {
			ID        string `json:"id"`
			Parent    string `json:"parent"`
			Author    string `json:"author"`
			AuthorID  string `json:"author_id"`
			Text      string `json:"text"`
			LikeCount int64  `json:"like_count"`
			Timestamp *int64 `json:"timestamp"`
		} `json:"comments"`
	}
	if err := json.NewDecoder(bytes.NewReader(output)).Decode(&video); err != nil {
		return Comments{}, fmt.Errorf("decode yt-dlp's answer: %w", err)
	}
	read := Comments{VideoID: video.ID, Disabled: video.Comments == nil, Comments: []Comment{}}
	if read.Disabled {
		return read, nil
	}
	for _, written := range *video.Comments {
		if written.Parent != "root" {
			continue
		}
		comment := Comment{ID: written.ID, Author: written.Author, AuthorChannelID: written.AuthorID, Text: written.Text, LikeCount: written.LikeCount}
		if written.Timestamp != nil {
			comment.PublishedAbout = time.Unix(*written.Timestamp, 0).UTC()
		}
		read.Comments = append(read.Comments, comment)
	}
	return read, nil
}
