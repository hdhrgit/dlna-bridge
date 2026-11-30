// Package server is the UPnP media server: it describes itself, answers the
// TVs' browse calls with the DVR's channels and recordings, serves the streams
// that go through it, and has the settings page.
package server

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dlna/internal/config"
	"dlna/internal/dvr"
	"dlna/internal/renderer"
	"dlna/internal/source"
	"dlna/internal/ssdp"
)

const (
	cdService = "urn:schemas-upnp-org:service:ContentDirectory:1"
	cmService = "urn:schemas-upnp-org:service:ConnectionManager:1"
)

type Config struct {
	Name, UUID, Version string
	DVR                 *dvr.Client
	// DVRPublic is the DVR's address as the TVs reach it. Empty: the DVR
	// address, with a loopback host swapped for the one the TV used to reach
	// this server (they run on the same machine).
	DVRPublic string
	// Settings say how each client is served.
	Settings *config.Store
	FFmpeg   string
	// SelfURL is this server's address as ffmpeg reaches it, for the streams
	// it reads back from here.
	SelfURL   string
	Bookmarks *Bookmarks
	// Debug logs each SOAP request and the start of its response.
	Debug bool
	Logf  func(format string, a ...any)
	// TrustedProxies are the proxies whose X-Forwarded-For and X-Forwarded-Host
	// are believed. Empty: no headers are, and the connection's address is the
	// client's.
	TrustedProxies []*net.IPNet
	// PlansDir is where the cut lists of recordings are kept between runs. Empty:
	// they are not.
	PlansDir string
	// PlanAheadBreaks is the fewest breaks a new recording must have to be
	// planned ahead by PlanAhead. 0: nothing is planned ahead.
	PlanAheadBreaks int
	// ClientName is what the DVR calls this program in its client list and
	// activity list. Empty: it is not registered, and the DVR names it by address.
	ClientName string
	// Logs is what the page shows of the log; Logf should write to it.
	Logs *LogBuffer
	// Discovery reports how discovery has gone.
	Discovery func() ssdp.Stats
	// ConfigPath is where the settings are kept, for the page to say.
	ConfigPath string
	// Playlist or DLNA, when set, is served in place of the DVR, which is then
	// nil. With none, the tree is empty: the source has not been found yet.
	Playlist *source.Playlist
	DLNA     *source.Server
	// NameFromSource has the TVs list the DLNA server's own name in place of
	// Name.
	NameFromSource bool
	// Source is the address given in place of the DVR, and SourceType what it
	// was found to be (empty while not yet found); both empty for -dvr.
	Source, SourceType string
	// UserAgent is what the bridge calls itself to a source that is not the DVR.
	UserAgent string
}

type Server struct {
	started time.Time
	now     func() time.Time // time.Now, but a test can set it
	ffmpeg  ffmpegCheck
	cfg     Config
	plans   plans
	clients clientLog
	jobs    jobs
	feeds   feeds
	notices chan struct{} // limits event notices going out at once

	regMu sync.Mutex
	reg   registration
	// regEvery is how often the registration is renewed, and regRetry the
	// shortest and longest wait after a failure; tests shorten them.
	regEvery                 time.Duration
	regRetryMin, regRetryMax time.Duration
	// planEvery is how often PlanAhead looks for new recordings, and
	// watchEvery how often WatchChanges looks for changed ones.
	planEvery, watchEvery, guideEvery time.Duration

	// subs are the TVs subscribed to ContentDirectory events; updateID is
	// the SystemUpdateID, which goes up when the recordings change.
	art       artStore // the pictures handed out at the bridge's address
	renderers renderer.Cache
	srcItems  srcItems // a DLNA source's items being played

	subsMu   sync.Mutex
	subs     map[string]*subscription
	updateID atomic.Int64
}

func New(cfg Config) *Server {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.Settings == nil {
		cfg.Settings, _ = config.Open("", config.Config{})
	}
	if cfg.SelfURL == "" {
		cfg.SelfURL = "http://127.0.0.1:8200"
	}
	s := &Server{cfg: cfg, started: time.Now(), now: time.Now, notices: make(chan struct{}, 8)}
	s.plans.dir, s.plans.logf = cfg.PlansDir, cfg.Logf
	s.regEvery, s.regRetryMin, s.regRetryMax = 30*time.Minute, 10*time.Second, 10*time.Minute
	s.watchEvery, s.guideEvery = watchEvery, guideEvery
	// Minutes since 1970 (mod a million): higher than before a restart, as a
	// TV that remembers it expects.
	s.updateID.Store(time.Now().Unix() / 60 % 1000000)
	s.planEvery = planAheadEvery
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.ui)
	mux.HandleFunc("GET /api/state", s.apiState)
	mux.HandleFunc("GET /api/caps", s.apiCaps)
	mux.HandleFunc("GET /api/log", s.apiLog)
	mux.HandleFunc("GET /api/renderers", s.apiRenderers)
	mux.HandleFunc("GET /api/browse", s.apiBrowse)
	mux.HandleFunc("GET /api/renderers/{id}", s.apiRenderer)
	mux.HandleFunc("POST /api/renderers/{id}/{do}", s.apiRenderer)
	mux.HandleFunc("PUT /api/config", s.apiSetConfig)
	// What only the DVR has, and the channels until there are some.
	needs := func(have func() bool, h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !have() {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}
	}
	dvrOnly := func() bool { return s.cfg.DVR != nil }
	hasChannels := func() bool { return s.channels() != nil }
	mux.HandleFunc("GET /channels.m3u", needs(dvrOnly, s.playlist))
	mux.HandleFunc("GET /api/collections", needs(dvrOnly, s.apiCollections))
	mux.HandleFunc("GET /description.xml", s.description)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		b, typ, _ := iconFile("logo48.png") // browsers take a PNG here
		w.Header().Set("Content-Type", typ)
		w.Write(b)
	})
	mux.HandleFunc("GET /art/{name}", s.serveArt)
	mux.HandleFunc("GET /icons/{name}", func(w http.ResponseWriter, r *http.Request) {
		b, typ, ok := iconFile(r.PathValue("name"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", typ)
		w.Write(b)
	})
	mux.HandleFunc("GET /scpd/ContentDirectory.xml", serveXML(contentDirectoryXML))
	mux.HandleFunc("GET /scpd/ConnectionManager.xml", serveXML(connectionManagerXML))
	mux.HandleFunc("POST /ctl/ContentDirectory", s.contentDirectory)
	mux.HandleFunc("POST /ctl/ConnectionManager", s.connectionManager)
	mux.HandleFunc("/evt/{service}", s.events)
	mux.HandleFunc("GET /stream/live/{number}", needs(hasChannels, s.streamLive))
	mux.HandleFunc("GET /stream/audio/{number}", needs(hasChannels, s.streamAudio))
	mux.HandleFunc("GET /stream/rec/{id}", needs(dvrOnly, s.streamRecording))
	mux.HandleFunc("GET /stream/adfree/{id}", needs(dvrOnly, s.streamAdFree))
	mux.HandleFunc("GET /stream/src/{id}", needs(func() bool { return s.cfg.DLNA != nil }, s.streamSource))
	mux.HandleFunc("GET /stream/srcaudio/{id}", needs(func() bool { return s.cfg.DLNA != nil }, s.streamSourceSound))
	return logRequests(s.cfg.Logf, s.cfg.Version, s.who, mux)
}

func logRequests(logf func(string, ...any), version string, who func(*http.Request) string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", serverHeader(version))
		// The settings page polls every few seconds and would drown the rest.
		p := r.URL.Path
		if strings.HasPrefix(p, "/ctl/") || strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/icons/") || strings.HasPrefix(p, "/art/") || p == "/" || p == "/favicon.ico" {
			h.ServeHTTP(w, r)
			return
		}
		if !strings.HasPrefix(p, "/stream/") {
			logf("http: %s %s %s from %s", r.Method, p, r.Header.Get("User-Agent"), who(r))
			h.ServeHTTP(w, r)
			return
		}
		// A stream: what part was asked for, and how it went, which is what
		// tells why a TV does not play something.
		rg := r.Header.Get("Range")
		if rg == "" {
			rg = "whole"
		}
		logf("http: %s %s %s %s from %s", r.Method, p, rg, r.Header.Get("User-Agent"), who(r))
		sw := &statusWriter{ResponseWriter: w}
		start := time.Now()
		h.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		how := ""
		if err := r.Context().Err(); err != nil {
			how = ", the client hung up"
		}
		logf("http: %s %s %s: %d, %s in %s%s", r.Method, p, rg, sw.status, sizeOf(sw.n), time.Since(start).Round(time.Millisecond), how)
	})
}

// statusWriter notes the status and the bytes of a response.
type statusWriter struct {
	http.ResponseWriter
	status int
	n      int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.n += int64(n)
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Flush() { w.FlushError() }

// sizeOf is a byte count for the log.
func sizeOf(n int64) string {
	switch {
	case n < 10<<10:
		return fmt.Sprintf("%d bytes", n)
	case n < 10<<20:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d MB", n>>20)
}

func serveXML(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		io.WriteString(w, body)
	}
}

func (s *Server) description(w http.ResponseWriter, r *http.Request) {
	body := strings.NewReplacer(
		"{{.Name}}", escape(s.name()),
		"{{.Version}}", escape(s.cfg.Version),
		"{{.UUID}}", escape(s.cfg.UUID),
	).Replace(descriptionXML)
	serveXML(body)(w, r)
}

// --- ContentDirectory

func (s *Server) contentDirectory(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Debug {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		s.cfg.Logf("debug: %s request from %s (%s): %s", r.URL.Path, s.who(r), r.Header.Get("SOAPAction"), body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		w = &recorder{ResponseWriter: w, logf: s.cfg.Logf, to: s.who(r)}
	}
	a, err := readAction(r.Body)
	if err != nil {
		writeFault(w, errInvalidAction)
		return
	}
	if a.Name == "Search" {
		s.cfg.Logf("soap: Search %s in %s from %s", a.Args["SearchCriteria"], a.Args["ContainerID"], s.who(r))
	} else {
		s.cfg.Logf("soap: %s %s %s from %s", a.Name, a.Args["BrowseFlag"], a.Args["ObjectID"], s.who(r))
	}
	switch a.Name {
	case "Browse":
		out, err := s.browse(r.Context(), s.viewOf(r), a.Args)
		if err != nil {
			s.fault(w, a, err)
			return
		}
		writeResponse(w, cdService, a.Name, out)
	case "Search":
		search := s.search
		if s.cfg.DLNA != nil {
			search = s.sourceSearch
		}
		out, err := search(r.Context(), s.viewOf(r), a.Args)
		if err != nil {
			s.fault(w, a, err)
			return
		}
		writeResponse(w, cdService, a.Name, out)
	case "GetSearchCapabilities":
		caps := searchCaps
		if s.cfg.DLNA != nil {
			caps = s.cfg.DLNA.SearchCaps() // its own: searches go on to it
		}
		writeResponse(w, cdService, a.Name, [][2]string{{"SearchCaps", caps}})
	case "GetSortCapabilities":
		writeResponse(w, cdService, a.Name, [][2]string{{"SortCaps", ""}})
	case "GetSystemUpdateID":
		writeResponse(w, cdService, a.Name, [][2]string{{"Id", s.systemUpdateID()}})
	case "X_GetFeatureList":
		writeResponse(w, cdService, a.Name, [][2]string{{"FeatureList", featureList}})
	case "X_SetBookmark":
		pos, _ := strconv.Atoi(a.Args["PosSecond"])
		if err := s.cfg.Bookmarks.Set(bookmarkID(a.Args["ObjectID"]), pos); err != nil {
			s.cfg.Logf("bookmark: %v", err)
		}
		s.bookmarkToDVR(r, bookmarkID(a.Args["ObjectID"]), pos)
		writeResponse(w, cdService, a.Name, nil)
	default:
		writeFault(w, errInvalidAction)
	}
}

func (s *Server) fault(w http.ResponseWriter, a action, err error) {
	se, ok := err.(*soapError)
	if !ok {
		s.cfg.Logf("soap: %s: %v", a.Name, err)
		se = &soapError{501, "Action Failed"}
	}
	writeFault(w, se)
}

// Samsung TVs ask for this before they show the server's folders.
const featureList = `<?xml version="1.0" encoding="UTF-8"?><Features xmlns="urn:schemas-upnp-org:av:avs" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:schemaLocation="urn:schemas-upnp-org:av:avs http://www.upnp.org/schemas/av/avs.xsd"><Feature name="samsung.com_BASICVIEW" version="1"><container id="` + idLive + `" type="object.item.videoItem"/><container id="` + idFavorites + `" type="object.item.videoItem"/><container id="` + idRecordings + `" type="object.item.videoItem"/></Feature></Features>`

// name is what the TVs list.
func (s *Server) name() string {
	if s.cfg.DLNA != nil && s.cfg.NameFromSource {
		if n := s.cfg.DLNA.Name(); n != "" {
			return n
		}
	}
	return s.cfg.Name
}

// The tree never changes shape, so the update id only says "the lists may be
// new": it moves on once a minute.
func (s *Server) systemUpdateID() string { return strconv.FormatInt(s.updateID.Load(), 10) }

// --- ConnectionManager

func (s *Server) connectionManager(w http.ResponseWriter, r *http.Request) {
	a, err := readAction(r.Body)
	if err != nil {
		writeFault(w, errInvalidAction)
		return
	}
	switch a.Name {
	case "GetProtocolInfo":
		writeResponse(w, cmService, a.Name, [][2]string{{"Source", sourceProtocols}, {"Sink", ""}})
	case "GetCurrentConnectionIDs":
		writeResponse(w, cmService, a.Name, [][2]string{{"ConnectionIDs", "0"}})
	case "GetCurrentConnectionInfo":
		writeResponse(w, cmService, a.Name, [][2]string{
			{"RcsID", "-1"}, {"AVTransportID", "-1"}, {"ProtocolInfo", ""},
			{"PeerConnectionManager", ""}, {"PeerConnectionID", "-1"},
			{"Direction", "Output"}, {"Status", "OK"},
		})
	default:
		writeFault(w, errInvalidAction)
	}
}

const sourceProtocols = "http-get:*:" + videoMIME + ":*,http-get:*:" + tsMIME + ":*"

// --- Eventing. Nothing here changes in a way worth pushing, but some TVs will
// not use a server that refuses subscriptions, and wait for the first event.

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	service := r.PathValue("service")
	var props [][2]string
	switch service {
	case "ContentDirectory":
		props = [][2]string{{"SystemUpdateID", s.systemUpdateID()}, {"ContainerUpdateIDs", ""}}
	case "ConnectionManager":
		props = [][2]string{{"SourceProtocolInfo", sourceProtocols}, {"SinkProtocolInfo", ""}, {"CurrentConnectionIDs", "0"}}
	default:
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case "SUBSCRIBE":
		sid := r.Header.Get("Sid")
		renewal := sid != ""
		cb := callback(r.Header.Get("Callback"), s.clientIP(r))
		if renewal {
			if service == "ContentDirectory" && !s.renew(sid) {
				// Not one of ours, as after a restart: the TV subscribes anew.
				http.Error(w, "no such subscription", http.StatusPreconditionFailed)
				return
			}
		} else {
			sid = "uuid:" + newUUID()
			if service == "ContentDirectory" && cb != "" {
				s.subscribe(sid, cb)
			}
		}
		w.Header().Set("Sid", sid)
		w.Header().Set("Timeout", "Second-1800")
		w.Header().Set("Server", serverHeader(s.cfg.Version))
		w.WriteHeader(http.StatusOK)
		if !renewal && cb != "" {
			s.notify(cb, sid, 0, props)
		}
	case "UNSUBSCRIBE":
		s.unsubscribe(r.Header.Get("Sid"))
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// callback takes the first address out of a CALLBACK header, but only one that
// is the subscriber's own: a TV's address and any port, over http. Anything else
// would have this server send requests wherever a client names.
func callback(h, from string) string {
	remote := net.ParseIP(from)
	if remote == nil {
		return ""
	}
	for _, part := range strings.Split(h, ">") {
		raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(part), "<"))
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "http" || u.User != nil || u.Host == "" {
			continue
		}
		ip := net.ParseIP(u.Hostname()) // a name would have to be looked up
		if ip == nil || !ip.Equal(remote) {
			continue
		}
		if p := u.Port(); p != "" {
			if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
				continue
			}
		}
		return u.String()
	}
	return ""
}

// notify sends an event in the background, unless enough are going out.
func (s *Server) notify(cb, sid string, seq int64, props [][2]string) {
	select {
	case s.notices <- struct{}{}:
		go func() {
			defer func() { <-s.notices }()
			s.sendEvent(cb, sid, seq, props)
		}()
	default: // enough are going out already
	}
}

func (s *Server) sendEvent(cb, sid string, seq int64, props [][2]string) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">`)
	for _, p := range props {
		b.WriteString("<e:property><" + p[0] + ">" + escape(p[1]) + "</" + p[0] + "></e:property>")
	}
	b.WriteString("</e:propertyset>")
	req, err := http.NewRequest("NOTIFY", cb, strings.NewReader(b.String()))
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", s.agent())
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("Nt", "upnp:event")
	req.Header.Set("Nts", "upnp:propchange")
	req.Header.Set("Sid", sid)
	req.Header.Set("Seq", strconv.FormatInt(seq, 10))
	c := &http.Client{
		Timeout: 5 * time.Second,
		// A redirect would send the request on to wherever the subscriber likes.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Do(req)
	if err != nil {
		s.cfg.Logf("event to %s: %v", cb, err)
		return
	}
	resp.Body.Close()
}

func serverHeader(version string) string {
	return "Linux UPnP/1.0 DLNADOC/1.50 dlna/" + version
}

// ServerHeader is the SERVER header for SSDP too.
func ServerHeader(version string) string { return serverHeader(version) }

// recorder logs the status and the start of a response.
type recorder struct {
	http.ResponseWriter
	logf   func(string, ...any)
	to     string
	status int
	logged bool
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if !r.logged {
		r.logged = true
		status := r.status
		if status == 0 {
			status = http.StatusOK
		}
		head := b
		if len(head) > 1500 {
			head = head[:1500]
		}
		r.logf("debug: response to %s: %d, %d bytes, %v: %s", r.to, status, len(b), r.Header(), head)
	}
	return r.ResponseWriter.Write(b)
}
