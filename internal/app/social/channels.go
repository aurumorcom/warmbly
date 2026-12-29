package social

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/warmbly/warmbly/internal/models"
	"github.com/warmbly/warmbly/internal/pkg/graphkit"
	"github.com/warmbly/warmbly/internal/pkg/safehttp"
)

// catalogTTL is how long GraphKit's channel catalog is reused before it is read again.
const catalogTTL = 10 * time.Minute

// Channels is GET /v1/social/channels.
type Channels struct {
	Channels []graphkit.SocialChannel `json:"channels"`
}

// Channels is GraphKit's channel catalog, cached; the built-in matrix answers when GraphKit cannot.
func (s *Service) Channels(ctx context.Context) *Channels {
	return &Channels{Channels: s.catalog(ctx)}
}

func (s *Service) catalog(ctx context.Context) []graphkit.SocialChannel {
	s.mu.Lock()
	cached, at := s.channels, s.channelsAt
	s.mu.Unlock()
	if len(cached) > 0 && s.now().Sub(at) < catalogTTL {
		return cached
	}
	if s.available() {
		rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		p, err := s.Store.API().Pricing(rctx)
		cancel()
		if err == nil && p != nil && p.Social != nil && len(p.Social.Channels) > 0 {
			s.mu.Lock()
			s.channels, s.channelsAt = p.Social.Channels, s.now()
			s.mu.Unlock()
			return p.Social.Channels
		}
		if err != nil {
			log.Debug().Err(err).Msg("social: reading the channel catalog failed; answering from the built-in one")
		}
	}
	if len(cached) > 0 {
		return cached
	}
	return builtinCatalog()
}

// builtinCatalog is the channel matrix Warmbly ships with, in GraphKit's shape.
func builtinCatalog() []graphkit.SocialChannel {
	out := make([]graphkit.SocialChannel, 0, len(models.SocialChannels))
	for _, ch := range models.SocialChannels {
		spec := models.SocialChannelSpecs[ch]
		c := graphkit.SocialChannel{Channel: ch, Label: spec.Label, AuthMethods: spec.AuthMethods, Actions: spec.Actions,
			Signals: spec.Signals, ConsentRequired: spec.ConsentRequired, ConsentBases: nonNil(spec.ConsentBases),
			MessageMaxChars: spec.MessageMaxChars, CommentMaxChars: spec.CommentMaxChars, VoiceNoteMaxSeconds: spec.VoiceNoteMaxSeconds,
			VoiceScriptMaxChars: spec.VoiceScriptMaxChars, InviteNoteMaxChars: spec.InviteNoteMaxChars, InmailSubjectMax: spec.InmailSubjectMax,
			InmailBodyMax: spec.InmailBodyMax, MaxPostAgeDays: spec.MaxPostAgeDays, Reactions: nonNil(spec.Reactions)}
		if len(spec.CookieRequired) > 0 {
			c.CookieNames = &graphkit.SocialCookieNames{Required: spec.CookieRequired, Optional: nonNil(spec.CookieOptional)}
		}
		out = append(out, c)
	}
	return out
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// channelSpec is one channel of the catalog, false when it has none of that name.
func (s *Service) channelSpec(ctx context.Context, channel string) (graphkit.SocialChannel, bool) {
	for _, c := range s.catalog(ctx) {
		if c.Channel == channel {
			return c, true
		}
	}
	return graphkit.SocialChannel{}, false
}

// offers reports whether a catalog entry lists v.
func offers(list []string, v string) bool { return slices.Contains(list, v) }

// BuiltinChannels is the catalog an instance without the add-on answers with.
func BuiltinChannels() *Channels {
	return &Channels{Channels: builtinCatalog()}
}

const youtubeOEmbedMaxBytes = 64 << 10

// ResolveYouTubeProfile resolves a YouTube handle, channel URL, or video/short URL (via public oEmbed) to a canonical handle and URL.
func ResolveYouTubeProfile(ctx context.Context, raw string) (handle, profileURL string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 500 {
		return "", "", errors.New("enter a YouTube handle or URL")
	}
	if h, _, ok := models.NormalizeSocialHandle(models.SocialYouTube, raw); ok {
		return h, models.YouTubeProfileURL(h), nil
	}
	target := raw
	if !strings.Contains(target, "://") {
		target = "https://" + target
	}
	u, perr := url.Parse(target)
	if perr != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", "", errors.New("not a YouTube URL")
	}
	host := strings.ToLower(u.Hostname())
	if host != "youtube.com" && host != "www.youtube.com" && host != "m.youtube.com" && host != "youtu.be" {
		return "", "", errors.New("only YouTube URLs can be resolved")
	}
	u.Scheme = "https"
	u.Fragment = ""
	endpoint := "https://www.youtube.com/oembed?url=" + url.QueryEscape(u.String()) + "&format=json"
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if rerr != nil {
		return "", "", rerr
	}
	resp, derr := safehttp.PublicClient(4 * time.Second).Do(req)
	if derr != nil {
		return "", "", errors.New("could not reach YouTube to resolve that link")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", errors.New("YouTube could not resolve that link to a channel")
	}
	var payload struct {
		AuthorURL string `json:"author_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, youtubeOEmbedMaxBytes)).Decode(&payload); err != nil {
		return "", "", errors.New("could not read YouTube's response")
	}
	h, _, ok := models.NormalizeSocialHandle(models.SocialYouTube, payload.AuthorURL)
	if !ok {
		return "", "", errors.New("YouTube did not return a valid channel URL")
	}
	return h, models.YouTubeProfileURL(h), nil
}
