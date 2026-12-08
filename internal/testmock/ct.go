// Package testmock is an in-process ChurchTools stand-in. It holds rows in a
// map so acceptance tests exercise real CRUD round-trips with no network and
// no live instance — PR CI must never touch eqrm or eqrm-dev.
package testmock

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type Server struct {
	*httptest.Server
	mu     sync.Mutex
	rows   map[string]map[string]any // collection -> id -> row
	nextID int
	// dropCreateID makes POST answer without an `id`, reproducing a CT reply
	// the provider must refuse rather than store as "".
	dropCreateID map[string]bool
	// requireCookie, when set, makes every REST route answer 401 unless the
	// request carries exactly this cookie -- so a session-mode test proves the
	// credential actually authenticated, rather than that the mock ignored it.
	requireCookie string
	requireCSRF   string
	// legacyRows are extra getMasterData row sets (e.g.
	// "privacy_policy_agreement_types"), id -> row, served read-only.
	legacyRows map[string]map[string]any
	// lastPut is the most recent PUT body per collection, verbatim, so a test
	// can assert what went over the wire rather than the merged row.
	lastPut map[string]map[string]any
	// lastPatch is the same for PATCH, so a test can assert that only the changed
	// keys went over the wire (and that clearing a value sent an explicit null).
	lastPatch map[string]map[string]any
	// lastPost is the same for POST (the create body as sent).
	lastPost map[string]map[string]any
	// groupInformLeader is settings.informLeader of a group the mock creates.
	// Live, a new group stands on false (eqrm-dev, 2026-10-26); a test sets it
	// true to tell "the provider sent nothing" from "the provider sent false".
	groupInformLeader bool
	// ignoreOnPut lists, per "collection/id", keys a PUT answers 200 to but does
	// not store. Live CT does this with isActive on built-in data fields such as
	// job (19): the "Aktiv" checkbox is locked in its own UI, and the PUT reply
	// already carries the old value (eqrm-dev, 2026-10-02).
	ignoreOnPut map[string]map[string]bool
	// ignoreOnPost lists, per collection, keys a POST answers 200 to but does not
	// store, the way live CT treats informLeader on a group create.
	ignoreOnPost map[string]map[string]bool
	// perm holds the permission routes' state (permissions.go).
	perm *permState
	// depthSt backs the per-group subgroup permission depth (groupdepth.go).
	depthSt *depthState
	// roleMembers makes DELETE /group/roles/{id} answer 409 (roles.go).
	roleMembers map[string]int
	// growPathDeletes counts DELETEs that removed a growth path (growpaths.go).
	growPathDeletes int
	// growPathPutHook: see SetGrowPathPutHook (growpaths.go).
	growPathPutHook func(row map[string]any)
	roleDeletes     int
	// failNextRoleGet and roleGetHook: see roles.go.
	failNextRoleGet bool
	roleGetHook     func(row map[string]any)
	// members and lastTypePost back the group type migration routes (grouptype.go).
	members         map[string][]int
	lastTypePost    map[string]map[string]any
	membersStatuses map[string][]string
	// dyn backs the dynamic group routes (dynamic.go).
	dyn map[string]*dynState

	// Login accounting. Live ChurchTools logs "Erfolgreich angemeldet ...
	// mittels logintoken" for every request that presents the token, whether
	// as /whoami?login_token= or as `Authorization: Login`. logins counts
	// exactly those.
	logins int
	// sessions are the cookies /whoami has issued and not yet expired.
	sessions   map[string]bool
	sessionSeq int
	// strictSessions makes REST and legacy routes demand an issued cookie (and
	// the CSRF token on writes), as a live instance does.
	strictSessions bool
	// whoami429 is how many /whoami calls still answer 429; retryAfter is the
	// header they carry.
	whoami429  int
	retryAfter string
	// whoamiFail is how many /whoami calls still answer whoamiFailStatus.
	whoamiFail int
	// failLeft requests still answer failStatus/failBody (see FailNext).
	failLeft         int
	failStatus       int
	failBody         string
	requests         int
	whoamiFailStatus int
}

// Logins is how many requests presented the login token so far.
func (s *Server) Logins() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logins
}

// FailWhoami makes the next n /whoami calls answer the given status.
func (s *Server) FailWhoami(n, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.whoamiFail, s.whoamiFailStatus = n, status
}

// Whoami429Left is how many 429 answers are still queued for /whoami.
func (s *Server) Whoami429Left() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.whoami429
}

// StrictSessions makes the mock reject any request without a cookie issued by
// /whoami (and any write without the CSRF token), so a test proves the client
// really authenticates by session rather than by a header the mock ignores.
func (s *Server) StrictSessions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.strictSessions = true
}

// ExpireSessions invalidates every cookie issued so far, as a CT session
// timeout does: the next request carrying one gets a 401.
func (s *Server) ExpireSessions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = map[string]bool{}
}

// RateLimitWhoami makes the next n /whoami calls answer 429 with the given
// Retry-After value (seconds, may be "").
func (s *Server) RateLimitWhoami(n int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.whoami429, s.retryAfter = n, retryAfter
}

// FailNext makes the next n non-whoami requests answer status with body, then
// behave normally.
func (s *Server) FailNext(n, status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failLeft, s.failStatus, s.failBody = n, status, body
}

// Requests is how many non-whoami requests the mock has seen.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

func New() *Server {
	s := &Server{rows: map[string]map[string]any{}, nextID: 1000, dropCreateID: map[string]bool{}, legacyRows: map[string]map[string]any{}, lastPut: map[string]map[string]any{}, lastPatch: map[string]map[string]any{}, lastPost: map[string]map[string]any{}, ignoreOnPut: map[string]map[string]bool{}, ignoreOnPost: map[string]map[string]bool{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// Seed installs a row at a known id, which is how import tests get something
// to import. Pass id 0 to cover the Mainz-campus case.
func (s *Server) Seed(collection string, id int, row map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows[collection] == nil {
		s.rows[collection] = map[string]any{}
	}
	row["id"] = float64(id)
	s.rows[collection][strconv.Itoa(id)] = row
}

// RequireSession makes the mock behave like a ChurchTools instance that only
// accepts this session: every read must carry the cookie, and every write must
// additionally carry the CSRF token. A token in an Authorization header is not
// accepted, which is the point -- in session mode there is no token.
//
// The gate sits ABOVE the legacy dispatch, so /index.php is held to the same
// session as the REST routes. Below it, handleLegacy's own check -- which only
// asserts the two headers are non-empty -- would pass a stale cookie or the
// wrong CSRF token, and a session-mode department test would go green without
// proving anything. Departments are written only through that path.
func (s *Server) RequireSession(cookie, csrf string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requireCookie, s.requireCSRF = cookie, csrf
}

// SeedLegacy installs a row in a getMasterData row set. Values are stored as
// given; pass strings to reproduce the legacy payload, which stringifies numbers.
func (s *Server) SeedLegacy(set, id string, row map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.legacyRows[set] == nil {
		s.legacyRows[set] = map[string]any{}
	}
	row["id"] = id
	s.legacyRows[set][id] = row
}

// LegacyRows returns a copy of one getMasterData row set, so a test can assert
// what a legacy write actually changed.
func (s *Server) LegacyRows(set string) map[string]map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]map[string]any{}
	for id, v := range s.legacyRows[set] {
		row := map[string]any{}
		for k, val := range v.(map[string]any) {
			row[k] = val
		}
		out[id] = row
	}
	return out
}

// LastPut returns a copy of the most recent PUT body sent to a collection, or
// nil if there was none.
func (s *Server) LastPut(collection string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastPut[collection] == nil {
		return nil
	}
	out := map[string]any{}
	for k, v := range s.lastPut[collection] {
		out[k] = v
	}
	return out
}

// GroupInformLeaderDefault sets settings.informLeader of groups created from now on.
func (s *Server) GroupInformLeaderDefault(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groupInformLeader = v
}

// ClearLastPatch forgets the last PATCH to a collection, so a test can assert
// that a step sent none.
func (s *Server) ClearLastPatch(collection string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.lastPatch, collection)
}

// LastPatch returns a copy of the most recent PATCH body sent to a collection,
// or nil if there was none.
func (s *Server) LastPatch(collection string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastPatch[collection] == nil {
		return nil
	}
	out := map[string]any{}
	for k, v := range s.lastPatch[collection] {
		out[k] = v
	}
	return out
}

// Remove deletes a row behind the provider's back, the way a deletion in the
// ChurchTools UI would.
func (s *Server) Remove(collection string, id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows[collection], strconv.Itoa(id))
}

// Row returns a copy of one stored row, or nil when there is none.
func (s *Server) Row(collection string, id int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[collection][strconv.Itoa(id)]
	if !ok {
		return nil
	}
	out := map[string]any{}
	for k, v := range row.(map[string]any) {
		out[k] = v
	}
	return out
}

// DropCreateID makes this collection's POST answer omit the id.
func (s *Server) DropCreateID(collection string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropCreateID[collection] = true
}

// IgnoreOnPut makes a PUT to collection/id accept these keys without storing
// them, the way CT treats isActive on a locked built-in data field.
func (s *Server) IgnoreOnPut(collection string, id int, keys ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := collection + "/" + strconv.Itoa(id)
	if s.ignoreOnPut[k] == nil {
		s.ignoreOnPut[k] = map[string]bool{}
	}
	for _, key := range keys {
		s.ignoreOnPut[k][key] = true
	}
}

// IgnoreOnPatch is IgnoreOnPut for PATCH: the request is answered 200 but the
// key is not stored. PUT and PATCH share one handler, so the two are the same
// switch; the name says which verb a test means. For groups the key is the
// top-level request key (e.g. "campusId"), not the stored information.* name.
func (s *Server) IgnoreOnPatch(collection string, id int, keys ...string) {
	s.IgnoreOnPut(collection, id, keys...)
}

// IgnoreOnPost makes a POST to collection accept these keys without storing them.
func (s *Server) IgnoreOnPost(collection string, keys ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ignoreOnPost[collection] == nil {
		s.ignoreOnPost[collection] = map[string]bool{}
	}
	for _, key := range keys {
		s.ignoreOnPost[collection][key] = true
	}
}

// LastPost returns the body of the most recent POST to a collection (nil if none).
func (s *Server) LastPost(collection string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastPost[collection] == nil {
		return nil
	}
	out := map[string]any{}
	for k, v := range s.lastPost[collection] {
		out[k] = v
	}
	return out
}

// Find returns the first row in a collection whose `field` equals `value`, so
// a test can assert on what the provider actually sent.
func (s *Server) Find(collection, field string, value any) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.rows[collection] {
		row := v.(map[string]any)
		if row[field] == value {
			return row
		}
	}
	return nil
}

// splitPath maps a request path onto (collection, id). CT nests some
// collections two deep (/group/grouptypes, /person/commentviewers), so the
// first segment alone is not enough to identify one.
func splitPath(path string) (collection, id string) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(path, "/api"), "/"), "/")
	switch parts[0] {
	case "group", "person":
		collection = "/" + parts[0] + "/" + parts[1]
		parts = parts[2:]
	default:
		collection = "/" + parts[0]
		parts = parts[1:]
	}
	if len(parts) > 0 {
		id = parts[0]
	}
	return collection, id
}

// supportedVerbs records which HTTP verbs ChurchTools actually serves for each
// collection. The mock used to answer every verb on every path, which meant an
// acceptance test could not tell a working endpoint from one that does not
// exist on a live instance: a resource built on a REST verb CT does not offer
// would still go green in CI.
//
// Add a collection here when you add a resource for it, with the verbs a real
// instance supports. An unregistered collection answers 404, exactly as CT does
// for a path it has no route for.
var supportedVerbs = map[string]map[string]bool{
	"/campuses": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPut:    true,
		http.MethodDelete: true,
	},
	"/group/grouptypes": {
		http.MethodGet:  true,
		http.MethodPost: true,
		http.MethodPut:  true,
	},
	"/statuses": {
		http.MethodGet:  true,
		http.MethodPost: true,
		http.MethodPut:  true,
	},
	"/person/commentviewers": {
		http.MethodGet:  true,
		http.MethodPost: true,
		http.MethodPut:  true,
	},
	// Growth paths: full CRUD, see growpaths.go.
	"/person/growpaths": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPut:    true,
		http.MethodDelete: true,
	},
	// Both serve full CRUD on a live instance (CT 3.137 OpenAPI).
	"/contactlabels": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPut:    true,
		http.MethodDelete: true,
	},
	"/person/relationshiptypes": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPut:    true,
		http.MethodDelete: true,
	},
	// Bereiche are READ-ONLY over REST, and there is no GET by id either: CT
	// serves the collection and nothing else. Every write goes through the
	// legacy master-data endpoint below. Registering POST/PUT here would
	// re-open exactly the hole this table was added to close.
	"/departments": {
		http.MethodGet: true,
	},
	// Group master data. Every verb here was verified against a LIVE eqrm-dev
	// (CT 3.137.0-RC20) on 2026-09-26 rather than read off a spec: POST answers
	// 201 with data.id, DELETE 204. DELETE additionally REQUIRES an explicit
	// dryRun=TRUE|FALSE query parameter — omitting it is a 400, not a default —
	// which nothing here exercises, because every resource orphans on destroy.
	"/group/targetgroups": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPut:    true, // 204, no body
		http.MethodDelete: true,
	},
	"/group/agegroups": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPut:    true, // 204, no body
		http.MethodDelete: true,
	},
	"/group/groupcategories": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPut:    true, // 200 WITH a body, unlike the two above
		http.MethodDelete: true,
	},
	// Groups. GET /groups/{id} and its 404 were probed read-only on eqrm-dev on
	// 2026-10-16; POST (201, data.id) and PATCH come from the OpenAPI spec. The
	// spec has no PUT on /groups/{id}, so none is registered. The PATCH response
	// code is NOT verified live (the mock answers 200 as the spec says), which is
	// why the provider reads the group back instead of trusting the reply.
	"/groups": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPatch:  true,
		http.MethodDelete: true,
	},
	// Data fields. Measured on eqrm-dev (CT 3.137) on 2026-09-29: PATCH answers
	// "Must be one of: GET, PUT, DELETE", and PUT replaces (see putRequired).
	"/dbfields": {
		http.MethodGet:    true,
		http.MethodPut:    true,
		http.MethodDelete: true,
	},
	// Group-type role definitions (CT 3.137 OpenAPI): GET list, POST 201, PUT 204
	// with no body, DELETE 204 or 409 with a deletion report. See roles.go.
	"/group/roles": {
		http.MethodGet:    true,
		http.MethodPost:   true,
		http.MethodPut:    true,
		http.MethodDelete: true,
	},
	// The session handshake the legacy endpoint requires.
	"/whoami":    {http.MethodGet: true},
	"/csrftoken": {http.MethodGet: true},
}

// collectionOnly lists collections CT serves ONLY as a whole: there is no
// GET /<collection>/{id}. Departments are the case that started this -- a Read
// that addresses one Bereich by id 404s on a live instance, and the resource
// must filter the collection instead.
var collectionOnly = map[string]bool{"/departments": true}

// legacyPath is CT's non-REST endpoint, outside /api entirely.
const legacyPath = "/index.php"

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.HasPrefix(r.Header.Get("Authorization"), "Login ") {
		s.logins++
	}
	if r.URL.Path == "/api/whoami" {
		if s.whoamiFail > 0 {
			s.whoamiFail--
			w.WriteHeader(s.whoamiFailStatus)
			return
		}
		if s.whoami429 > 0 {
			s.whoami429--
			if s.retryAfter != "" {
				w.Header().Set("Retry-After", s.retryAfter)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			writeData(w, map[string]any{"message": "too many logins"})
			return
		}
		if r.URL.Query().Get("login_token") != "" {
			s.logins++ // only an accepted login is logged by CT
		}
	}
	if r.URL.Path != "/api/whoami" && r.URL.Path != "/api/csrftoken" {
		s.requests++
		if s.failLeft > 0 {
			s.failLeft--
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(s.failStatus)
			w.Write([]byte(s.failBody))
			return
		}
	}
	if s.strictSessions && r.URL.Path != "/api/whoami" && r.URL.Path != "/api/csrftoken" {
		ck, err := r.Cookie("ChurchTools_ct")
		if (err != nil || !s.sessions[ck.Value]) && r.URL.Path == legacyPath {
			// Live CT answers the legacy endpoint 200 + this envelope, not 401.
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"status": "error", "message": "Session expired!"})
			return
		}
		if err != nil || !s.sessions[ck.Value] {
			w.WriteHeader(http.StatusUnauthorized)
			writeData(w, map[string]any{"message": "no or expired session"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("CSRF-Token") != "csrf-test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			writeData(w, map[string]any{"message": "CSRF-Token is invalid"})
			return
		}
	}

	if s.requireCookie != "" {
		if r.Header.Get("Cookie") != s.requireCookie {
			w.WriteHeader(http.StatusUnauthorized)
			writeData(w, map[string]any{"message": "no or wrong session cookie"})
			return
		}
		if r.Method != http.MethodGet && r.Header.Get("CSRF-Token") != s.requireCSRF {
			w.WriteHeader(http.StatusUnauthorized)
			writeData(w, map[string]any{"message": "CSRF-Token is invalid"})
			return
		}
	}

	if r.URL.Path == legacyPath {
		s.handleLegacy(w, r)
		return
	}

	if s.handlePermissions(w, r) {
		return
	}
	if s.handleGroupType(w, r) {
		return
	}
	if s.handleDynamic(w, r) {
		return
	}

	collection, id := splitPath(r.URL.Path)

	verbs, known := supportedVerbs[collection]
	if !known {
		w.WriteHeader(http.StatusNotFound)
		writeData(w, map[string]any{
			"message": "unknown collection " + collection +
				" -- register it in testmock.supportedVerbs with the verbs a live instance supports",
		})
		return
	}
	if !verbs[r.Method] {
		w.WriteHeader(http.StatusMethodNotAllowed)
		writeData(w, map[string]any{
			"message": "ChurchTools serves no " + r.Method + " on " + collection,
		})
		return
	}
	if id != "" && collectionOnly[collection] {
		w.WriteHeader(http.StatusNotFound)
		writeData(w, map[string]any{
			"message": "ChurchTools serves no " + collection + "/{id} -- filter the collection instead",
		})
		return
	}

	switch collection {
	case "/whoami":
		// The handshake that buys the session cookie. ct-cli records that the
		// login_token must arrive as a QUERY PARAM: an Authorization header
		// yields a null CSRF token on a live instance.
		if r.URL.Query().Get("login_token") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			writeData(w, map[string]any{"message": "login_token query param required"})
			return
		}
		s.sessionSeq++
		val := "session-" + strconv.Itoa(s.sessionSeq)
		if s.sessions == nil {
			s.sessions = map[string]bool{}
		}
		s.sessions[val] = true
		http.SetCookie(w, &http.Cookie{Name: "ChurchTools_ct", Value: val})
		writeData(w, map[string]any{"id": 1, "firstName": "Test"})
		return
	case "/csrftoken":
		if r.Header.Get("Cookie") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			writeData(w, map[string]any{"message": "no session cookie"})
			return
		}
		writeData(w, "csrf-test-token")
		return
	}

	if s.rows[collection] == nil {
		s.rows[collection] = map[string]any{}
	}

	if collection == "/group/roles" && s.handleRoleWrite(w, r, id) {
		return
	}
	if collection == growPathCollection && s.handleGrowPathWrite(w, r, id) {
		return
	}

	switch {
	case r.Method == http.MethodGet && id == "":
		// Ordered by id so paging is deterministic; CT pages list endpoints and
		// reports progress in meta.pagination, so the mock must too -- otherwise
		// a client that reads only page 1 still looks correct here.
		ids := make([]int, 0, len(s.rows[collection]))
		for k := range s.rows[collection] {
			n, _ := strconv.Atoi(k)
			ids = append(ids, n)
		}
		sort.Ints(ids)

		page, limit := pageParams(r)
		lastPage := 1
		if limit > 0 {
			lastPage = (len(ids) + limit - 1) / limit
			if lastPage == 0 {
				lastPage = 1
			}
		}
		lo := (page - 1) * limit
		hi := lo + limit
		if lo > len(ids) {
			lo = len(ids)
		}
		if hi > len(ids) {
			hi = len(ids)
		}
		list := []any{}
		for _, n := range ids[lo:hi] {
			list = append(list, s.rows[collection][strconv.Itoa(n)])
		}
		writeDataMeta(w, list, map[string]any{
			"pagination": map[string]any{"current": page, "lastPage": lastPage},
		})
	case r.Method == http.MethodGet:
		row, ok := s.rows[collection][id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeData(w, row)
	case r.Method == http.MethodPost:
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		s.lastPost[collection] = map[string]any{}
		for k, v := range body {
			s.lastPost[collection][k] = v
		}
		for k := range s.ignoreOnPost[collection] {
			delete(body, k)
		}
		if collection == "/groups" {
			if missing := groupMissing(body); missing != "" {
				w.WriteHeader(http.StatusBadRequest)
				writeData(w, map[string]any{"message": "There are validation errors", "missing": missing})
				return
			}
			body = groupRow(body, s.groupInformLeader)
		}
		s.nextID++
		body["id"] = float64(s.nextID)
		s.rows[collection][strconv.Itoa(s.nextID)] = body
		s.keepOneDefault(collection, strconv.Itoa(s.nextID), body)
		if s.dropCreateID[collection] {
			reply := map[string]any{}
			for k, v := range body {
				if k != "id" {
					reply[k] = v
				}
			}
			writeData(w, reply)
			return
		}
		writeData(w, body)
	case r.Method == http.MethodPut || r.Method == http.MethodPatch:
		row, ok := s.rows[collection][id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.Method == http.MethodPatch {
			s.lastPatch[collection] = body
			// Live CT: `400 groupTypeId: validation.always.invalid`. The type moves
			// through POST /groups/{id}/grouptype (grouptype.go).
			if _, has := body["groupTypeId"]; has && collection == "/groups" {
				w.WriteHeader(http.StatusBadRequest)
				writeData(w, map[string]any{"message": "groupTypeId: validation.always.invalid"})
				return
			}
		}
		if r.Method == http.MethodPut {
			s.lastPut[collection] = body
			if missing := missingKeys(body, putRequired[collection]); len(missing) > 0 {
				w.WriteHeader(http.StatusBadRequest)
				writeData(w, map[string]any{"message": "There are validation errors", "missing": missing})
				return
			}
		}
		existing := row.(map[string]any)
		ignored := s.ignoreOnPut[collection+"/"+id]
		if collection == "/groups" {
			applyGroupPatch(existing, body, ignored)
			writeData(w, existing)
			return
		}
		stored := map[string]any{}
		for k, v := range body {
			if !ignored[k] {
				stored[k] = v
				existing[k] = v
			}
		}
		s.keepOneDefault(collection, id, stored)
		if putNoContent[collection] {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeData(w, existing)
	case r.Method == http.MethodDelete:
		delete(s.rows[collection], id)
		writeData(w, map[string]any{})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// groupInfoKeys are the request keys CT stores under a group's `information`
// object; name stays top level. Requests are flat, rows are nested.
var groupInfoKeys = []string{"groupTypeId", "groupStatusId", "campusId"}

// groupMissing names the keys a live POST /groups rejects the body without.
// campusId is optional: null or absent both mean "no campus".
func groupMissing(body map[string]any) string {
	var missing []string
	for _, k := range []string{"name", "groupTypeId", "groupStatusId"} {
		if v, ok := body[k]; !ok || v == nil {
			missing = append(missing, k)
		}
	}
	return strings.Join(missing, ", ")
}

// groupRow turns a flat create request into CT's stored shape. campusId is
// ALWAYS present in information, null when unset (eqrm-dev read probe,
// 2026-10-16).
func groupRow(body map[string]any, informLeader bool) map[string]any {
	info := map[string]any{"campusId": nil}
	for _, k := range groupInfoKeys {
		if v, ok := body[k]; ok {
			info[k] = v
		}
	}
	// settings.informLeader is always served. POST ignores the flat key, as live
	// CT does (eqrm-dev, 2026-10-26); only PATCH writes it.
	// settings.sendDefaultSignUpMail stands on true for a new group and, like informLeader,
	// POST ignores the flat key (eqrm-dev, 2026-12-08).
	// settings.visibility defaults to "restricted" and, unlike informLeader, POST takes
	// it (eqrm-dev, 2026-11-06). Live CT stores any string without validating it.
	visibility := "restricted"
	if v, ok := body["visibility"].(string); ok {
		visibility = v
	}
	return map[string]any{
		"name":        body["name"],
		"information": info,
		"settings":    map[string]any{"informLeader": informLeader, "visibility": visibility, "sendDefaultSignUpMail": true},
	}
}

// applyGroupPatch merges a flat PATCH into the nested row. `campusId: null`
// stores null (assumed to clear on a live instance; unverified).
func applyGroupPatch(row, body map[string]any, ignored map[string]bool) {
	info, _ := row["information"].(map[string]any)
	if info == nil {
		info = map[string]any{}
		row["information"] = info
	}
	for k, v := range body {
		if ignored[k] {
			continue
		}
		if k == "name" {
			row[k] = v
			continue
		}
		if k == "informLeader" || k == "visibility" || k == "sendDefaultSignUpMail" {
			settings, _ := row["settings"].(map[string]any)
			if settings == nil {
				settings = map[string]any{}
				row["settings"] = settings
			}
			settings[k] = v
			continue
		}
		for _, ik := range groupInfoKeys {
			if k == ik {
				info[k] = v
			}
		}
	}
}

// putNoContent lists the collections whose live PUT answers 204 with an EMPTY
// body rather than the updated row. Answering those with a body here is what
// let an Update that choked on "" pass every test.
var putNoContent = map[string]bool{
	"/group/targetgroups": true,
	"/group/agegroups":    true,
}

// putRequired lists, per collection, the keys a live PUT rejects the body
// without. On /dbfields a partial PUT {isNewPersonField} is a 400 naming
// useAsPlaceholder, securityLevel, sortKey and deleteOnArchive (eqrm-dev,
// 2026-09-29) — a PUT there REPLACES, so an Update that sends only the managed
// attribute must fail here as it does on the instance.
var putRequired = map[string][]string{
	"/dbfields": {"useAsPlaceholder", "securityLevel", "sortKey", "deleteOnArchive"},
}

func missingKeys(body map[string]any, required []string) []string {
	var missing []string
	for _, k := range required {
		if _, ok := body[k]; !ok {
			missing = append(missing, k)
		}
	}
	return missing
}

// keepOneDefault models CT's single default contact label: writing
// isDefault=true on one label unsets it on every other.
func (s *Server) keepOneDefault(collection, id string, body map[string]any) {
	if collection != "/contactlabels" || body["isDefault"] != true {
		return
	}
	for other, row := range s.rows[collection] {
		if other != id {
			row.(map[string]any)["isDefault"] = false
		}
	}
}

// pageParams reads CT's ?page=&limit= pair, defaulting to one big page.
func pageParams(r *http.Request) (page, limit int) {
	page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 {
		limit = 1000
	}
	return page, limit
}

func writeDataMeta(w http.ResponseWriter, v any, meta map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": v, "meta": meta})
}

// writeBare answers without the `data` envelope, as the dynamic-group endpoints do.
func writeBare(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeData(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": v})
}

// handleLegacy serves POST /index.php?q=<module>/ajax — form-encoded, and with
// a {status,data} envelope where a FAILURE is still HTTP 200. Tests that only
// checked the status code would pass against a broken call, so the mock models
// the envelope faithfully, including the "unknown function" error CT returns.
func (s *Server) handleLegacy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("CSRF-Token") == "" || r.Header.Get("Cookie") == "" {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]any{"status": "error", "message": "CSRF-Token is invalid"})
		return
	}
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	writeStatus := func(v map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": v})
	}
	writeErr := func(msg string) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"status": "error", "message": msg})
	}

	switch r.Form.Get("func") {
	case "getMasterData":
		payload := map[string]any{}
		for set, rows := range s.legacyRows {
			payload[set] = rows
		}
		payload["masterDataTables"] = map[string]any{
			"7": map[string]any{
				"id":        7,
				"tablename": "cdb_bereich",
				"desc": map[string]any{
					"bezeichnung": map[string]any{"field": "bezeichnung"},
					"kuerzel":     map[string]any{"field": "kuerzel"},
					"sortkey":     map[string]any{"field": "sortkey"},
				},
			},
			// Same columns as on both eqrm hosts (CT 3.137).
			"31": map[string]any{
				"id":        31,
				"tablename": "cdb_privacy_policy_agreement_types",
				"shortname": "privacy_policy_agreement_types",
				"desc": map[string]any{
					"id":          map[string]any{"field": "id"},
					"bezeichnung": map[string]any{"field": "bezeichnung"},
					"deletable":   map[string]any{"field": "deletable"},
					"sortkey":     map[string]any{"field": "sortkey"},
				},
			},
		}
		if strings.HasPrefix(r.URL.Query().Get("q"), "churchauth") {
			payload["churchauth"] = map[string]any{"group": s.churchauthGroups()}
		}
		if s.perm != nil {
			s.perm.authTableCalls++
			if s.perm.authTableFails {
				writeErr("getMasterData failed")
				return
			}
			payload["auth_table"] = s.perm.authTable()
		}
		writeStatus(payload)
	case "updateDeepNo":
		s.updateDeepNo(map[string]string{
			"domain_type": r.Form.Get("domain_type"), "domain_id": r.Form.Get("domain_id"), "deep_no": r.Form.Get("deep_no"),
		})
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": nil})
	case "saveMasterData":
		if r.Form.Get("table") == "cdb_privacy_policy_agreement_types" {
			s.savePrivacyAgreementType(r, writeStatus, writeErr)
			return
		}
		if r.Form.Get("table") != "cdb_bereich" {
			writeErr("unknown table " + r.Form.Get("table"))
			return
		}
		row := map[string]any{}
		for n := 0; ; n++ {
			col := r.Form.Get(fmt.Sprintf("col%d", n))
			if col == "" {
				break
			}
			row[col] = r.Form.Get(fmt.Sprintf("value%d", n))
		}
		// Translate the legacy column names back to the REST names the
		// collection read serves, so a write is visible to the next GET.
		rest := map[string]any{
			"name":   row["bezeichnung"],
			"shorty": row["kuerzel"],
		}
		if v, ok := row["sortkey"]; ok {
			n, _ := strconv.Atoi(fmt.Sprint(v))
			rest["sortKey"] = float64(n)
		}
		if s.rows["/departments"] == nil {
			s.rows["/departments"] = map[string]any{}
		}
		if id := r.Form.Get("id"); id != "" {
			existing, ok := s.rows["/departments"][id]
			if !ok {
				writeErr("no such row " + id)
				return
			}
			target := existing.(map[string]any)
			for k, v := range rest {
				target[k] = v
			}
		} else {
			s.nextID++
			rest["id"] = float64(s.nextID)
			s.rows["/departments"][strconv.Itoa(s.nextID)] = rest
		}
		writeStatus(nil)
	default:
		// CT validates function names rather than ignoring unknown ones.
		writeErr("Function " + r.Form.Get("func") + " was not defined as Function!")
	}
}

// savePrivacyAgreementType mirrors CT's legacy write for
// cdb_privacy_policy_agreement_types: an empty id creates (and answers with NO
// id), a set id updates. Rows are stored the way getMasterData serves them —
// every value a string — and a new custom row is deletable, like on CT.
func (s *Server) savePrivacyAgreementType(r *http.Request, ok func(map[string]any), fail func(string)) {
	const set = "privacy_policy_agreement_types"
	cols := map[string]string{}
	for n := 0; ; n++ {
		col := r.Form.Get(fmt.Sprintf("col%d", n))
		if col == "" {
			break
		}
		cols[col] = r.Form.Get(fmt.Sprintf("value%d", n))
	}
	if s.legacyRows[set] == nil {
		s.legacyRows[set] = map[string]any{}
	}
	if id := r.Form.Get("id"); id != "" {
		existing, found := s.legacyRows[set][id]
		if !found {
			fail("no such row " + id)
			return
		}
		row := existing.(map[string]any)
		for k, v := range cols {
			row[k] = v
		}
		ok(nil)
		return
	}
	s.nextID++
	id := strconv.Itoa(s.nextID)
	row := map[string]any{"id": id, "deletable": "1", "sortkey": "0"}
	for k, v := range cols {
		row[k] = v
	}
	s.legacyRows[set][id] = row
	ok(nil)
}
