package server

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"dlna/internal/dvr"
)

// collectionFolders is a folder for each channel collection made in the
// Channels apps, in the DVR's order, leaving out those hidden on the settings
// page and those with no channel the bridge shows (hidden, or from a source
// that is gone).
func (s *Server) collectionFolders(ctx context.Context, v view) ([]object, error) {
	all, err := s.collectionList(ctx, v)
	if err != nil {
		return nil, err
	}
	hidden := s.cfg.Settings.Collections().Hidden
	var out []object
	for _, c := range all {
		if !slices.Contains(hidden, c.slug) {
			out = append(out, c.obj)
		}
	}
	return out, nil
}

// pinnedCollections are the collections pinned on the settings page, in that
// order, as folders at the top, above Live TV. A pinned one that is gone or
// has no channel shown is left out.
func (s *Server) pinnedCollections(ctx context.Context, v view) ([]object, error) {
	pinned := s.cfg.Settings.Collections().Pinned
	if len(pinned) == 0 || s.cfg.DVR == nil {
		return nil, nil
	}
	all, err := s.collectionList(ctx, v)
	if err != nil {
		return nil, err
	}
	var out []object
	for _, slug := range pinned {
		for _, c := range all {
			if c.slug == slug {
				o := c.obj
				o.Parent = idRoot
				out = append(out, o)
			}
		}
	}
	return out, nil
}

type collectionEntry struct {
	slug string
	obj  object
}

// collectionList is every collection that has a channel shown, as a folder.
func (s *Server) collectionList(ctx context.Context, v view) ([]collectionEntry, error) {
	if s.cfg.DVR == nil {
		return nil, nil
	}
	cs, err := s.cfg.DVR.Collections(ctx)
	if err != nil {
		return nil, err
	}
	all, err := s.channels().AllChannels(ctx)
	if err != nil {
		return nil, err
	}
	var out []collectionEntry
	for _, c := range cs {
		n := len(collectionChannels(c, all))
		if n == 0 {
			continue
		}
		title := strings.TrimSpace(c.Name)
		if title == "" {
			title = "Collection " + c.Slug
		}
		out = append(out, collectionEntry{c.Slug, object{ID: "coll/" + url.PathEscape(c.Slug), Parent: idCollections, Title: title, Folder: true, Children: n, Art: s.folderArt(v, idCollections)}})
	}
	return out, nil
}

// apiCollections lists the collections with a channel shown, for the settings
// page to pin and hide them.
func (s *Server) apiCollections(w http.ResponseWriter, r *http.Request) {
	all, err := s.collectionList(r.Context(), s.viewOf(r))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	type entry struct {
		Slug     string `json:"slug"`
		Name     string `json:"name"`
		Channels int    `json:"channels"`
	}
	out := []entry{}
	for _, c := range all {
		out = append(out, entry{c.slug, c.obj.Title, c.obj.Children})
	}
	writeJSON(w, http.StatusOK, out)
}

// collectionItems lists one collection's channels in its order, each played
// from its own source.
func (s *Server) collectionItems(ctx context.Context, v view, escaped string) ([]object, error) {
	slug, err := url.PathUnescape(escaped)
	if err != nil || s.cfg.DVR == nil {
		return nil, errNoSuchObject
	}
	cs, err := s.cfg.DVR.Collections(ctx)
	if err != nil {
		return nil, err
	}
	all, err := s.channels().AllChannels(ctx)
	if err != nil {
		return nil, err
	}
	now, err := s.channels().NowPlaying(ctx)
	if err != nil {
		s.cfg.Logf("guide: %v", err)
	}
	for _, c := range cs {
		if c.Slug != slug {
			continue
		}
		var out []object
		for _, ch := range collectionChannels(c, all) {
			id := "collch/" + escaped + "/" + url.PathEscape(ch.ID)
			out = append(out, s.channelObject(v, ch, id, "coll/"+escaped, ch.SourceID, now[ch.Number]))
		}
		if out == nil {
			return nil, errNoSuchObject
		}
		return out, nil
	}
	return nil, errNoSuchObject
}

// collectionChannels finds a collection's channels among those shown, in its
// order, each once. An item names a channel by its id, or else by its station
// (the first channel of that station).
func collectionChannels(c dvr.Collection, all []dvr.Channel) []dvr.Channel {
	byID := map[string]int{}
	byStation := map[string]int{}
	for i, ch := range all {
		if _, ok := byID[ch.ID]; !ok {
			byID[ch.ID] = i
		}
		if _, ok := byStation[ch.StationID]; !ok && ch.StationID != "" {
			byStation[ch.StationID] = i
		}
	}
	seen := map[int]bool{}
	var out []dvr.Channel
	for _, item := range c.Items {
		i, ok := byID[item]
		if !ok {
			i, ok = byStation[item]
		}
		if !ok || seen[i] {
			continue
		}
		seen[i] = true
		out = append(out, all[i])
	}
	return out
}
