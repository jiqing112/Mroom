// Package jellyfin speaks the Jellyfin / Emby REST API well enough for mobile
// music clients to sign in, browse the library and stream audio.
//
// Jellyfin and Emby share almost the same surface, so one implementation serves
// both: Jellyfin mounts at the site root, Emby under /emby.
package jellyfin

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mrome/internal/ratelimit"
	"mrome/internal/store"
	"mrome/internal/util"
)

const (
	serverName    = "Mrome"
	serverVersion = "10.9.11"
	productName   = "Jellyfin Server"
)

// MountPaths are the root-level prefixes Jellyfin clients hit. Registering them
// keeps the SPA fallback from swallowing the API (all are case-distinct from the
// web routes, which are lowercase).
var MountPaths = []string{
	"/System/",
	"/Users/",
	"/Users",
	"/Items/",
	"/Items",
	"/Audio/",
	"/Artists/",
	"/Artists",
	"/MusicGenres",
	"/UserViews",
	"/Sessions/",
	"/Sessions",
	"/UserFavoriteItems/",
	"/UserItems/",
	"/DisplayPreferences/",
	"/Branding/",
	"/Plugins",
	"/QuickConnect/",
}

type Server struct {
	Store    *store.Store
	secret   []byte
	serverID string
	prefix   string
	// loginGuard throttles password guessing through AuthenticateByName, the
	// one unauthenticated entry point of this API.
	loginGuard *ratelimit.Guard
}

func New(st *store.Store, prefix string) *Server {
	secret := []byte(st.GetSetting("secret", "mrome"))
	return &Server{
		Store:      st,
		secret:     secret,
		serverID:   util.MD5Hex("mrome-jellyfin-server", string(secret)),
		prefix:     prefix,
		loginGuard: ratelimit.New(8, 5*time.Minute),
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Nothing in this API needs a large body; cap it so a single request
	// cannot buffer unbounded data into memory (authenticate is reachable
	// without credentials).
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
	}
	path := r.URL.Path
	if s.prefix != "" {
		path = strings.TrimPrefix(path, s.prefix)
	}
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		path = "/"
	}

	switch {
	case path == "/System/Info/Public":
		s.infoPublic(w)
	case path == "/System/Info":
		s.info(w, r)
	case path == "/System/Ping":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Jellyfin Server"))
	case path == "/Users/AuthenticateByName":
		s.authenticate(w, r)
	case path == "/Users/Me":
		s.me(w, r)
	case path == "/Users":
		// User enumeration is an authenticated capability upstream; anonymous
		// callers get nothing beyond the public system info.
		if _, ok := s.tokenUser(r); !ok {
			util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
			return
		}
		s.listUsers(w, r)
	case strings.HasPrefix(path, "/Users/"):
		// /Users/{id}/FavoriteItems/{itemId} and /Users/{id}/PlayedItems/{itemId}
		if id, ok := segmentAfter(path, "FavoriteItems"); ok {
			s.favorite(w, r, id)
			return
		}
		if id, ok := segmentAfter(path, "PlayedItems"); ok {
			s.played(w, r, id)
			return
		}
		s.userByID(w, r, strings.TrimPrefix(path, "/Users/"))
	case strings.HasPrefix(path, "/UserFavoriteItems/"):
		s.favorite(w, r, normID(strings.Split(strings.TrimPrefix(path, "/UserFavoriteItems/"), "/")[0]))
	case path == "/Items":
		s.items(w, r)
	case strings.HasPrefix(path, "/Items/"):
		s.itemPath(w, r, strings.TrimPrefix(path, "/Items/"))
	case strings.HasPrefix(path, "/Audio/"):
		s.audioPath(w, r, strings.TrimPrefix(path, "/Audio/"))
	case path == "/Artists" || path == "/Artists/AlbumArtists":
		s.artists(w, r)
	case strings.HasPrefix(path, "/Artists/"):
		s.artist(w, r, strings.TrimPrefix(path, "/Artists/"))
	case path == "/MusicGenres":
		s.genres(w, r)
	case path == "/UserViews":
		s.userViews(w, r)
	case strings.HasPrefix(path, "/Sessions/Playing"):
		s.playing(w, r)
	case path == "/Sessions":
		util.WriteJSON(w, 200, map[string]any{})
	case strings.HasPrefix(path, "/DisplayPreferences/"):
		util.WriteJSON(w, 200, map[string]any{"CustomPrefs": map[string]any{}})
	case path == "/Branding/Configuration":
		util.WriteJSON(w, 200, map[string]any{"SplashscreenEnabled": false, "LoginDisclaimer": ""})
	case path == "/Plugins":
		util.WriteJSON(w, 200, []any{})
	case strings.HasPrefix(path, "/QuickConnect/"):
		util.WriteJSON(w, 404, map[string]any{"error": "QuickConnect 未启用"})
	default:
		util.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "接口不存在"})
	}
}

// ------------------------------------------------------------------ auth

func (s *Server) tokenUser(r *http.Request) (*store.User, bool) {
	tok := strings.TrimSpace(r.Header.Get("X-Emby-Token"))
	if tok == "" {
		tok = strings.TrimSpace(r.Header.Get("X-MediaBrowser-Token"))
	}
	if tok == "" {
		tok = strings.TrimSpace(r.URL.Query().Get("api_key"))
	}
	if tok == "" {
		if a := r.Header.Get("Authorization"); strings.Contains(a, `Token="`) {
			if i := strings.Index(a, `Token="`); i >= 0 {
				rest := a[i+7:]
				if j := strings.Index(rest, `"`); j > 0 {
					tok = rest[:j]
				}
			}
		}
	}
	if tok == "" {
		return nil, false
	}
	uid, ver, ok := util.ParseJWT(tok, s.secret)
	if !ok {
		return nil, false
	}
	u, err := s.Store.GetUserByID(uid)
	if err != nil || u.SessionVersion != ver {
		return nil, false
	}
	return u, true
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) {
	key := util.ClientKey(r)
	if s.loginGuard.Blocked(key) {
		util.WriteJSON(w, http.StatusTooManyRequests, map[string]any{"error": "尝试次数过多，请 5 分钟后再试"})
		return
	}
	var req struct {
		Username string `json:"Username"`
		Pw       string `json:"Pw"`
		Password string `json:"Password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		util.WriteJSON(w, 400, map[string]any{"error": "请求格式错误"})
		return
	}
	if req.Pw == "" {
		req.Pw = req.Password
	}
	u, err := s.Store.Authenticate(strings.TrimSpace(req.Username), req.Pw)
	if err != nil {
		s.loginGuard.Fail(key)
		time.Sleep(300 * time.Millisecond)
		util.WriteJSON(w, 401, map[string]any{"error": "用户名或密码错误"})
		return
	}
	s.loginGuard.Reset(key)
	token := util.SignJWT(s.secret, u.ID, u.SessionVersion, 30*24*time.Hour)
	util.WriteJSON(w, 200, map[string]any{
		"User":        s.userDto(u),
		"SessionInfo": map[string]any{"Id": util.RandomHex(16), "UserId": u.ID, "UserName": u.Username},
		"AccessToken": token,
		"ServerId":    s.serverID,
	})
}

func (s *Server) userDto(u *store.User) map[string]any {
	return map[string]any{
		"Id":                    u.ID,
		"Name":                  u.Username,
		"ServerId":              s.serverID,
		"HasPassword":           true,
		"HasConfiguredPassword": true,
		"PrimaryImageTag":       "",
		"LastLoginDate":         time.Now().UTC().Format("2006-01-02T15:04:05.0000000Z"),
		"Policy": map[string]any{
			"IsAdministrator":                u.IsAdmin,
			"IsHidden":                       false,
			"IsDisabled":                     false,
			"EnableAllFolders":               true,
			"EnableMediaPlayback":            true,
			"EnableAudioPlaybackTranscoding": false,
			"EnableContentDownloading":       true,
		},
		"Configuration": map[string]any{"PlayDefaultAudioTrack": true},
	}
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	u, ok := s.tokenUser(r)
	if !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	util.WriteJSON(w, 200, s.userDto(u))
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	users, _ := s.Store.ListUsers()
	out := make([]any, 0, len(users))
	for i := range users {
		out = append(out, s.userDto(&users[i]))
	}
	util.WriteJSON(w, 200, out)
}

// ------------------------------------------------------------------ items

func (s *Server) items(w http.ResponseWriter, r *http.Request) {
	u, ok := s.tokenUser(r)
	if !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	q := r.URL.Query()
	userID := u.ID
	// Reading another user's annotations is an admin capability, same as the
	// upstream server; regular clients are pinned to their own account.
	if v := q.Get("userId"); v != "" && u.IsAdmin {
		userID = v
	}
	limit := atoi(q.Get("Limit"), 200)
	if limit <= 0 || limit > 2000 {
		limit = 200
	}
	start := atoi(q.Get("StartIndex"), 0)
	if start < 0 {
		start = 0
	}
	types := strings.ToLower(q.Get("IncludeItemTypes"))
	search := strings.TrimSpace(q.Get("SearchTerm"))
	parent := normID(q.Get("ParentId"))
	favorites := strings.Contains(strings.ToLower(q.Get("Filters")), "isfavorite")

	var items []any
	total := 0

	wantSongs := types == "" || strings.Contains(types, "audio") || strings.Contains(types, "musicvideo")
	wantAlbums := strings.Contains(types, "musicalbum")
	wantArtists := strings.Contains(types, "musicartist")

	// A ParentId pointing at an album means "songs of that album"; an artist id
	// means "songs of that artist". Neither may fall through to the unfiltered
	// library listing below.
	if parent != "" && wantSongs {
		if a, err := s.Store.GetAlbum(userID, parent, true); err == nil {
			for _, song := range a.Songs {
				items = append(items, s.songItem(song))
			}
			util.WriteJSON(w, 200, map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
			return
		}
		if _, err := s.Store.GetArtist(userID, parent); err == nil {
			f := store.SongFilter{ArtistID: parent, Limit: limit, Offset: start}
			if favorites {
				f.StarredOnly = true
			}
			songs, _ := s.Store.ListSongs(userID, f)
			total, _ = s.Store.CountSongsFiltered(userID, f)
			for _, song := range songs {
				items = append(items, s.songItem(song))
			}
			if items == nil {
				items = []any{}
			}
			util.WriteJSON(w, 200, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": start})
			return
		}
	}

	if wantArtists && types != "" && !wantSongs && !wantAlbums {
		artists, _ := s.Store.ListArtists(userID)
		total = len(artists)
		items = s.sliceArtists(artists, start, limit)
	} else if wantAlbums && !wantSongs {
		var albums []store.Album
		if favorites {
			albums, _ = s.Store.StarredAlbums(userID)
			// StarredAlbums returns the whole list; honour the same search and
			// paging contract the non-favorite path follows.
			if search != "" {
				lower := strings.ToLower(search)
				var kept []store.Album
				for _, a := range albums {
					if strings.Contains(strings.ToLower(a.Name), lower) || strings.Contains(strings.ToLower(a.Artist), lower) {
						kept = append(kept, a)
					}
				}
				albums = kept
			}
			total = len(albums)
			if start < len(albums) {
				end := start + limit
				if end > len(albums) {
					end = len(albums)
				}
				albums = albums[start:end]
			} else {
				albums = nil
			}
		} else {
			albums, _ = s.Store.ListAlbums(userID, store.AlbumFilter{Search: search, Limit: limit, Offset: start})
			all, _ := s.Store.ListAlbums(userID, store.AlbumFilter{Search: search, Limit: 0})
			total = len(all)
		}
		for _, a := range albums {
			items = append(items, s.albumItem(a))
		}
	} else {
		f := store.SongFilter{Search: search, Limit: limit, Offset: start}
		if favorites {
			f.StarredOnly = true
		}
		songs, _ := s.Store.ListSongs(userID, f)
		total, _ = s.Store.CountSongsFiltered(userID, f)
		for _, song := range songs {
			items = append(items, s.songItem(song))
		}
	}
	if items == nil {
		items = []any{}
	}
	util.WriteJSON(w, 200, map[string]any{"Items": items, "TotalRecordCount": total, "StartIndex": start})
}

func (s *Server) sliceArtists(list []store.Artist, start, limit int) []any {
	out := []any{}
	for i := start; i < len(list) && len(out) < limit; i++ {
		out = append(out, s.artistItem(list[i]))
	}
	return out
}

func (s *Server) itemPath(w http.ResponseWriter, r *http.Request, rest string) {
	u, ok := s.tokenUser(r)
	if !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	parts := strings.Split(rest, "/")
	id := normID(parts[0])
	if len(parts) >= 3 && strings.EqualFold(parts[1], "Images") {
		s.image(w, r, id)
		return
	}
	if len(parts) >= 2 && strings.EqualFold(parts[1], "Similar") {
		util.WriteJSON(w, 200, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		return
	}
	// Resolve the id across the three item kinds; song ids win.
	if song, err := s.Store.GetSong(u.ID, id); err == nil {
		util.WriteJSON(w, 200, s.songItem(*song))
		return
	}
	if album, err := s.Store.GetAlbum(u.ID, id, false); err == nil {
		util.WriteJSON(w, 200, s.albumItem(*album))
		return
	}
	if artist, err := s.Store.GetArtist(u.ID, id); err == nil {
		util.WriteJSON(w, 200, s.artistItem(*artist))
		return
	}
	util.WriteJSON(w, 404, map[string]any{"error": "条目不存在"})
}

func (s *Server) artists(w http.ResponseWriter, r *http.Request) {
	u, ok := s.tokenUser(r)
	if !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	artists, _ := s.Store.ListArtists(u.ID)
	items := make([]any, 0, len(artists))
	for _, a := range artists {
		items = append(items, s.artistItem(a))
	}
	util.WriteJSON(w, 200, map[string]any{"Items": items, "TotalRecordCount": len(items)})
}

func (s *Server) artist(w http.ResponseWriter, r *http.Request, rest string) {
	u, ok := s.tokenUser(r)
	if !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	id := normID(strings.Split(rest, "/")[0])
	artist, err := s.Store.GetArtist(u.ID, id)
	if err != nil {
		util.WriteJSON(w, 404, map[string]any{"error": "艺术家不存在"})
		return
	}
	util.WriteJSON(w, 200, s.artistItem(*artist))
}

func (s *Server) genres(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.tokenUser(r); !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	genres, _ := s.Store.Genres()
	items := make([]any, 0, len(genres))
	for _, g := range genres {
		items = append(items, map[string]any{
			"Id":   util.MD5Hex("genre", g.Name),
			"Name": g.Name,
			"Type": "MusicGenre",
		})
	}
	util.WriteJSON(w, 200, map[string]any{"Items": items, "TotalRecordCount": len(items)})
}

func (s *Server) userViews(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.tokenUser(r); !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	items := []any{
		map[string]any{
			"Id": "mrome-music", "Name": "音乐库", "Type": "CollectionFolder",
			"CollectionType": "music", "IsFolder": true,
			"ImageTags": map[string]any{}, "ServerId": s.serverID,
		},
	}
	util.WriteJSON(w, 200, map[string]any{"Items": items, "TotalRecordCount": 1})
}

func (s *Server) playing(w http.ResponseWriter, r *http.Request) {
	u, ok := s.tokenUser(r)
	if !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	if r.Method == http.MethodPost {
		var req struct {
			ItemId        string `json:"ItemId"`
			PositionTicks int64  `json:"PositionTicks"`
			IsPaused      bool   `json:"IsPaused"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		// Only count a play when the client reports stopping past the intro, the
		// same threshold the web player and Subsonic endpoint use.
		if strings.HasSuffix(r.URL.Path, "/Stopped") && req.ItemId != "" && req.PositionTicks > 30*10000000 {
			_ = s.Store.Scrobble(u.ID, normID(req.ItemId), time.Now().Unix())
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// favorite maps Jellyfin's favourite endpoints onto the shared annotations table.
func (s *Server) favorite(w http.ResponseWriter, r *http.Request, id string) {
	u, ok := s.tokenUser(r)
	if !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	star := r.Method == http.MethodPost || r.Method == http.MethodPut
	kind := "song"
	if _, err := s.Store.GetSong(u.ID, id); err != nil {
		if _, err := s.Store.GetAlbum(u.ID, id, false); err == nil {
			kind = "album"
		} else if _, err := s.Store.GetArtist(u.ID, id); err == nil {
			kind = "artist"
		} else {
			util.WriteJSON(w, 404, map[string]any{"error": "条目不存在"})
			return
		}
	}
	if err := s.Store.SetStar(u.ID, id, kind, star); err != nil {
		util.WriteJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	util.WriteJSON(w, 200, map[string]any{"IsFavorite": star})
}

// played marks an item as played (or unplayed) from the client.
func (s *Server) played(w http.ResponseWriter, r *http.Request, id string) {
	u, ok := s.tokenUser(r)
	if !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut:
		_ = s.Store.Scrobble(u.ID, id, time.Now().Unix())
	case http.MethodDelete:
		// "Mark as unplayed": report the same success the clients expect, but
		// actually clear the play record so the web UI stays in sync.
		_ = s.Store.Unscrobble(u.ID, id)
	}
	util.WriteJSON(w, 200, map[string]any{})
}

func (s *Server) userByID(w http.ResponseWriter, r *http.Request, rest string) {
	if _, ok := s.tokenUser(r); !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	id := normID(strings.Split(rest, "/")[0])
	u, err := s.Store.GetUserByID(id)
	if err != nil {
		util.WriteJSON(w, 404, map[string]any{"error": "用户不存在"})
		return
	}
	util.WriteJSON(w, 200, s.userDto(u))
}

// ------------------------------------------------------------------ media

func (s *Server) audioPath(w http.ResponseWriter, r *http.Request, rest string) {
	if _, ok := s.tokenUser(r); !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	// /Audio/{id}/stream or /Audio/{id}/stream.mp3 or /Audio/{id}/universal
	parts := strings.Split(rest, "/")
	id := normID(parts[0])
	f, err := s.Store.GetSongFile(id)
	if err != nil {
		http.Error(w, "歌曲不存在", http.StatusNotFound)
		return
	}
	if err := util.ServeMedia(w, r, f.Path, f.ContentType, false); err != nil {
		http.Error(w, "音频文件不可用", http.StatusNotFound)
	}
}

func (s *Server) image(w http.ResponseWriter, r *http.Request, id string) {
	path, mime := s.cover(id)
	if path == "" {
		http.Error(w, "无封面", http.StatusNotFound)
		return
	}
	if err := util.ServeImage(w, r, path, mime, ""); err != nil {
		http.Error(w, "无封面", http.StatusNotFound)
	}
}

func (s *Server) cover(id string) (string, string) {
	return s.Store.CoverPath(id)
}

// ------------------------------------------------------------------ dtos

func (s *Server) songItem(song store.Song) map[string]any {
	ticks := int64(song.Duration * 10000000)
	tag := imageTag(song.AlbumID)
	albumArtist := song.AlbumArtist
	if albumArtist == "" {
		albumArtist = song.Artist
	}
	genres := []string{}
	if song.Genre != "" {
		genres = append(genres, song.Genre)
	}
	return map[string]any{
		"Id":                   song.ID,
		"Name":                 song.Title,
		"ServerId":             s.serverID,
		"Type":                 "Audio",
		"MediaType":            "Audio",
		"IsFolder":             false,
		"Album":                song.Album,
		"AlbumId":              song.AlbumID,
		"AlbumArtist":          albumArtist,
		"AlbumArtists":         []any{map[string]any{"Id": song.ArtistID, "Name": albumArtist}},
		"Artists":              []string{song.Artist},
		"ArtistItems":          []any{map[string]any{"Id": song.ArtistID, "Name": song.Artist}},
		"RunTimeTicks":         ticks,
		"IndexNumber":          song.Track,
		"ParentIndexNumber":    song.Disc,
		"ProductionYear":       song.Year,
		"Genres":               genres,
		"ParentId":             song.AlbumID,
		"Path":                 song.Artist + "/" + song.Album + "/" + song.Title,
		"Container":            song.Suffix,
		"LocationType":         "FileSystem",
		"ImageTags":            map[string]any{"Primary": tag},
		"AlbumPrimaryImageTag": tag,
		"MediaSources": []any{map[string]any{
			"Id":                   song.ID,
			"Name":                 filepath.Base(song.Path),
			"Container":            song.Suffix,
			"Size":                 song.Size,
			"RunTimeTicks":         ticks,
			"Bitrate":              song.Bitrate * 1000,
			"Type":                 "Default",
			"SupportsDirectPlay":   true,
			"SupportsDirectStream": true,
			"MediaStreams": []any{map[string]any{
				"Type": "Audio", "Codec": song.Suffix, "Index": 0, "IsDefault": true,
			}},
		}},
		"UserData": map[string]any{
			"PlayCount":             song.PlayCount,
			"IsFavorite":            song.Starred,
			"PlaybackPositionTicks": 0,
			"Played":                song.PlayCount > 0,
		},
	}
}

func (s *Server) albumItem(a store.Album) map[string]any {
	ticks := int64(a.Duration) * 10000000
	tag := imageTag(a.ID)
	genres := []string{}
	if a.Genre != "" {
		genres = append(genres, a.Genre)
	}
	return map[string]any{
		"Id":             a.ID,
		"Name":           a.Name,
		"ServerId":       s.serverID,
		"Type":           "MusicAlbum",
		"MediaType":      "Audio",
		"IsFolder":       true,
		"AlbumArtist":    a.Artist,
		"AlbumArtists":   []any{map[string]any{"Id": a.ArtistID, "Name": a.Artist}},
		"Artists":        []string{a.Artist},
		"ArtistItems":    []any{map[string]any{"Id": a.ArtistID, "Name": a.Artist}},
		"ParentId":       a.ArtistID,
		"ChildCount":     a.SongCount,
		"SongCount":      a.SongCount,
		"RunTimeTicks":   ticks,
		"ProductionYear": a.Year,
		"Genres":         genres,
		"ImageTags":      map[string]any{"Primary": tag},
		"UserData": map[string]any{
			"PlayCount": 0, "IsFavorite": a.Starred, "PlaybackPositionTicks": 0,
		},
	}
}

func (s *Server) artistItem(a store.Artist) map[string]any {
	tag := imageTag(a.ID)
	return map[string]any{
		"Id":         a.ID,
		"Name":       a.Name,
		"ServerId":   s.serverID,
		"Type":       "MusicArtist",
		"MediaType":  "Audio",
		"IsFolder":   true,
		"ChildCount": a.AlbumCount,
		"AlbumCount": a.AlbumCount,
		"SongCount":  a.SongCount,
		"ImageTags":  map[string]any{"Primary": tag},
		"UserData":   map[string]any{"IsFavorite": a.Starred, "PlayCount": 0},
	}
}

func imageTag(id string) string {
	if id == "" {
		return ""
	}
	return util.MD5Hex("img", id)[:16]
}

// ------------------------------------------------------------------ system

func (s *Server) infoPublic(w http.ResponseWriter) {
	util.WriteJSON(w, 200, map[string]any{
		"ServerName":             serverName,
		"Version":                serverVersion,
		"ProductName":            productName,
		"OperatingSystem":        "",
		"Id":                     s.serverID,
		"StartupWizardCompleted": true,
		"LocalAddress":           "",
	})
}

func (s *Server) info(w http.ResponseWriter, r *http.Request) {
	// Only /System/Info/Public is anonymous upstream; the full info reveals
	// version details to anyone and stays behind the token here too.
	if _, ok := s.tokenUser(r); !ok {
		util.WriteJSON(w, 401, map[string]any{"error": "未登录"})
		return
	}
	util.WriteJSON(w, 200, map[string]any{
		"ServerName":                 serverName,
		"Version":                    serverVersion,
		"ProductName":                productName,
		"Id":                         s.serverID,
		"OperatingSystem":            "",
		"SystemUpdateLevel":          "Release",
		"HasPendingRestart":          false,
		"StartupWizardCompleted":     true,
		"OperatingSystemDisplayName": "",
		"CanSelfRestart":             false,
		"CanLaunchWebBrowser":        false,
		"WebPath":                    "",
	})
}

// ------------------------------------------------------------------ helpers

func atoi(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// normID accepts the dashed GUID form some clients send and returns the bare
// lowercase hex id used by the store.
func normID(id string) string {
	id = strings.TrimSpace(id)
	id = strings.ReplaceAll(id, "-", "")
	return strings.ToLower(id)
}

// segmentAfter pulls the first path segment that follows "/<marker>/".
func segmentAfter(path, marker string) (string, bool) {
	needle := "/" + marker + "/"
	i := strings.Index(path, needle)
	if i < 0 {
		return "", false
	}
	rest := path[i+len(needle):]
	if j := strings.Index(rest, "/"); j >= 0 {
		rest = rest[:j]
	}
	rest = normID(rest)
	return rest, rest != ""
}
