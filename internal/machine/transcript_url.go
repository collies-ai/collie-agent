package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// TranscriptURL posts a session's transcript to a transcript URL collie gave a webhook dispatch
// (`{{transcript_url}}`): the same body ({seq, events}) and answers as POST /machine/v1/sessions/:id/transcript, with
// no Authorization header and no registered machine. The URL itself is the credential: it is never logged nor written
// to disk.
type TranscriptURL struct {
	URL       string
	HTTP      *http.Client
	UserAgent string
}

// PostTranscript sends one ordered batch and returns the last seq collie holds. sessionID is ignored: the URL names
// the session. Errors are the machine client's (*TranscriptGap, ErrGone, ErrTranscriptRejected), except that 401 and
// 403 are ErrGone too: the URL is refused, and no pairing can fix it.
func (t *TranscriptURL) PostTranscript(ctx context.Context, _, seq int64, events any) (int64, error) {
	b, err := json.Marshal(map[string]any{"seq": seq, "events": events})
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.URL, bytes.NewReader(b))
	if err != nil {
		return 0, errors.New("the transcript URL is invalid")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if t.UserAgent != "" {
		req.Header.Set("User-Agent", t.UserAgent)
	}
	httpClient := t.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		// A *url.Error names the URL, which is the credential: keep only what went wrong.
		var ue *url.Error
		if errors.As(err, &ue) {
			return 0, fmt.Errorf("posting to the transcript URL: %w", ue.Err)
		}
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return 0, fmt.Errorf("%w: the transcript URL was refused (HTTP %d)", ErrGone, resp.StatusCode)
		}
		return 0, transcriptError(&StatusError{Status: resp.StatusCode, Body: snippet})
	}
	var out struct {
		AckedSeq int64 `json:"acked_seq"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, fmt.Errorf("unexpected answer from collie: %w", err)
	}
	return out.AckedSeq, nil
}
