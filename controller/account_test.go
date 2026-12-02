package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func installTestAccountStore(t *testing.T) string {
	t.Helper()
	original := accountStore
	adminToken := "admin-session"
	store := &AccountStore{
		path: filepath.Join(t.TempDir(), "webssh-db.json"),
		db: accountDB{
			Users: map[string]StoredUser{
				"admin":   {Username: "admin", PasswordHash: "unused", CreatedAt: 1, IsAdmin: true},
				"member1": {Username: "member1", PasswordHash: "unused", CreatedAt: 2, IsAdmin: false},
			},
			Sessions: map[string]StoredSession{
				adminToken: {Username: "admin", ExpiresAt: time.Now().Add(time.Hour).Unix()},
			},
			Scripts: map[string]StoredScripts{},
			Shares:  map[string]StoredShare{},
		},
	}
	accountStore = store
	t.Cleanup(func() { accountStore = original })
	return adminToken
}

func createAccountSessionForTest(t *testing.T, username string) string {
	t.Helper()
	accountStore.mu.Lock()
	token, _, err := createLoginSession(username)
	accountStore.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func performAccountJSON(t *testing.T, handler gin.HandlerFunc, method, target string, body any, token string) *httptest.ResponseRecorder {
	t.Helper()
	if target == "/api/scripts/sync" {
		if values, ok := body.(map[string]any); ok {
			cloned := make(map[string]any, len(values)+2)
			for key, value := range values {
				cloned[key] = value
			}
			if _, exists := cloned["account"]; !exists && accountStore != nil {
				if session, found := accountStore.db.Sessions[token]; found {
					cloned["account"] = session.Username
					if _, hasRevision := cloned["baseRevision"]; !hasRevision {
						cloned["baseRevision"] = accountStore.db.Scripts[session.Username].Revision
					}
				}
			}
			body = cloned
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	request := httptest.NewRequest(method, target, bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	}
	context.Request = request
	if strings.HasPrefix(target, "/api/admin/accounts/") {
		context.Params = gin.Params{{Key: "username", Value: strings.TrimPrefix(target, "/api/admin/accounts/")}}
	}
	handler(context)
	return recorder
}

type accountRequestHookReader struct {
	reader io.Reader
	hook   func()
}

func TestAuthSetPreferencesPersistsOnlyForCurrentAccount(t *testing.T) {
	adminToken := installTestAccountStore(t)
	memberToken := createAccountSessionForTest(t, "member1")
	const path = "/api/auth/preferences"
	for _, tc := range []struct {
		token, username, preference string
		status                      int
	}{
		{"", "member1", "once", http.StatusUnauthorized},
		{memberToken, "admin", "once", http.StatusConflict},
		{memberToken, "member1", "automatic", http.StatusBadRequest},
		{memberToken, "member1", "once", http.StatusOK},
	} {
		response := performAccountJSON(t, AuthSetPreferences, http.MethodPut, path, map[string]string{
			"account": tc.username, "hostKeyPreference": tc.preference,
		}, tc.token)
		if response.Code != tc.status {
			t.Fatalf("preference %q for %q: got %d, want %d: %s", tc.preference, tc.username, response.Code, tc.status, response.Body.String())
		}
	}
	reloaded := &AccountStore{path: accountStore.path}
	if err := reloaded.load(); err != nil {
		t.Fatal(err)
	}
	if got := reloaded.db.Users["member1"].HostKeyPreference; got != "once" {
		t.Fatalf("stored member preference = %q, want once", got)
	}
	if got := reloaded.db.Users["admin"].HostKeyPreference; got != "" {
		t.Fatalf("another account's preference changed to %q", got)
	}
	response := performAccountJSON(t, AuthMe, http.MethodGet, "/api/auth/me", nil, memberToken)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"hostKeyPreference":"once"`) {
		t.Fatalf("/auth/me did not return the saved preference: %s", response.Body.String())
	}
	makeAccountStorePersistenceFail(t)
	response = performAccountJSON(t, AuthSetPreferences, http.MethodPut, path, map[string]string{
		"account": "admin", "hostKeyPreference": "cancel",
	}, adminToken)
	if response.Code != http.StatusInternalServerError || accountStore.db.Users["admin"].HostKeyPreference != "" {
		t.Fatalf("failed save changed the admin preference: %d %s", response.Code, response.Body.String())
	}
}

func (reader *accountRequestHookReader) Read(buffer []byte) (int, error) {
	if reader.hook != nil {
		hook := reader.hook
		reader.hook = nil
		hook()
	}
	return reader.reader.Read(buffer)
}

func TestSanitizeScriptCategoriesDeduplicatesAfterTruncation(t *testing.T) {
	prefix := strings.Repeat("a", 80)
	categories := sanitizeScriptCategories([]ScriptCategory{
		{ID: prefix + "x", Name: "first", Emoji: "1️⃣"},
		{ID: prefix + "y", Name: "second", Emoji: "2️⃣"},
	})
	if len(categories) != 1 {
		t.Fatalf("expected one category after truncated ID collision, got %d", len(categories))
	}
	if categories[0].ID != prefix {
		t.Fatalf("unexpected sanitized ID length/value: %q", categories[0].ID)
	}
}

func TestSanitizeScriptReferencesAndFutureTimestamp(t *testing.T) {
	categories := []ScriptCategory{{ID: "valid", Name: "Valid", Emoji: "✅"}}
	items := sanitizeScriptCategoryReferences([]ScriptBookmark{
		{Name: "kept", Cmd: "true", CategoryID: "valid"},
		{Name: "cleaned", Cmd: "false", CategoryID: "missing"},
	}, categories)
	if items[0].CategoryID != "valid" || items[1].CategoryID != "" {
		t.Fatalf("unexpected category reference cleanup: %#v", items)
	}
	now := time.Now().UnixMilli()
	if got := sanitizeScriptUpdatedAt(now+int64(time.Hour/time.Millisecond), now); got != now {
		t.Fatalf("far-future timestamp was not clamped: got %d want %d", got, now)
	}
	if got := sanitizeScriptUpdatedAt(-1, now); got != 0 {
		t.Fatalf("negative timestamp was not clamped to zero: %d", got)
	}
}

func TestSyncScriptBookmarksRejectsInvalidMode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := installTestAccountStore(t)
	recorder := performAccountJSON(t, SyncScriptBookmarks, http.MethodPost, "/api/scripts/sync", map[string]any{
		"mode": "overwrite-everything",
	}, token)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid mode, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if len(accountStore.db.Scripts) != 0 {
		t.Fatalf("invalid mode mutated script storage: %#v", accountStore.db.Scripts)
	}
}

func TestAdminUpdateRejectsMalformedJSONAndCrossOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := installTestAccountStore(t)
	router := gin.New()
	router.POST("/api/admin/update", SameOriginOnly(), AdminUpdate)

	request := func(body, origin string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "http://webssh.example/api/admin/update", strings.NewReader(body))
		req.Host = "webssh.example"
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		router.ServeHTTP(recorder, req)
		return recorder
	}

	if recorder := request(`{"force":`, "http://webssh.example"); recorder.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON returned %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder := request(`null`, "http://webssh.example"); recorder.Code != http.StatusBadRequest {
		t.Fatalf("null JSON returned %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder := request(`{"force":false} {}`, "http://webssh.example"); recorder.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON returned %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder := request(`{"force":true}`, "https://evil.example"); recorder.Code != http.StatusForbidden {
		t.Fatalf("cross-origin update returned %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestLoginRejectsCrossOriginAndNonJSONRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	installTestAccountStore(t)
	router := gin.New()
	router.POST("/api/auth/login", SameOriginOnly(), AuthLogin)

	request := func(contentType, origin string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "https://webssh.example/api/auth/login", strings.NewReader(`{"username":"admin","password":"password"}`))
		req.Host = "webssh.example"
		req.Header.Set("Content-Type", contentType)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		router.ServeHTTP(recorder, req)
		return recorder
	}

	if recorder := request("application/json", "https://evil.example"); recorder.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login returned %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder := request("text/plain", "https://webssh.example"); recorder.Code != http.StatusBadRequest {
		t.Fatalf("text/plain login returned %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestSyncScriptBookmarksRejectsOversizedWorkspace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := installTestAccountStore(t)
	command := strings.Repeat("x", 20000)
	items := make([]ScriptBookmark, maxScriptBookmarks)
	for i := range items {
		items[i] = ScriptBookmark{Name: "large", Cmd: command}
	}
	recorder := performAccountJSON(t, SyncScriptBookmarks, http.MethodPost, "/api/scripts/sync", map[string]any{
		"mode":    "push",
		"scripts": items,
	}, token)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized script workspace returned %d: %s", recorder.Code, recorder.Body.String())
	}
	if _, exists := accountStore.db.Scripts["admin"]; exists {
		t.Fatal("oversized script workspace mutated storage")
	}
}

func TestSyncScriptBookmarksCleansOrphansAndFutureClock(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := installTestAccountStore(t)
	recorder := performAccountJSON(t, SyncScriptBookmarks, http.MethodPost, "/api/scripts/sync", map[string]any{
		"mode":      "push",
		"updatedAt": time.Now().Add(24 * time.Hour).UnixMilli(),
		"categories": []ScriptCategory{
			{ID: "ops", Name: "Ops", Emoji: "🛠️"},
		},
		"scripts": []ScriptBookmark{
			{Name: "valid", Cmd: "uptime", CategoryID: "ops"},
			{Name: "orphan", Cmd: "whoami", CategoryID: "missing"},
		},
	}, token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected successful push, got %d: %s", recorder.Code, recorder.Body.String())
	}
	stored := accountStore.db.Scripts["admin"]
	if len(stored.Items) != 2 {
		t.Fatalf("expected two stored scripts, got %#v", stored.Items)
	}
	if stored.Items[0].CategoryID != "ops" || stored.Items[1].CategoryID != "" {
		t.Fatalf("orphan category was not cleaned: %#v", stored.Items)
	}
	if stored.UpdatedAt > time.Now().Add(time.Second).UnixMilli() {
		t.Fatalf("future timestamp remained in storage: %d", stored.UpdatedAt)
	}
}

func TestSyncScriptBookmarksRevalidatesAccountSession(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, state := range []string{"deleted", "recreated", "revoked", "expired"} {
		for _, mode := range []string{"push", "pull"} {
			t.Run(state+"/"+mode, func(t *testing.T) {
				adminToken := installTestAccountStore(t)
				memberToken := createAccountSessionForTest(t, "member1")
				payload, err := json.Marshal(map[string]any{
					"account":      "member1",
					"mode":         mode,
					"baseRevision": 0,
					"scripts":      []ScriptBookmark{{ID: "old-account-item", Name: "Private script", Cmd: "echo private-data"}},
					"categories":   []ScriptCategory{},
				})
				if err != nil {
					t.Fatal(err)
				}
				var afterRevocation accountDB
				body := &accountRequestHookReader{
					reader: bytes.NewReader(payload),
					hook: func() {
						switch state {
						case "deleted", "recreated":
							deleted := performAccountJSON(t, AdminDeleteAccount, http.MethodDelete, "/api/admin/accounts/member1", nil, adminToken)
							if deleted.Code != http.StatusOK {
								t.Fatalf("delete returned %d: %s", deleted.Code, deleted.Body.String())
							}
							if state == "recreated" {
								recreated := performAccountJSON(t, AdminCreateAccount, http.MethodPost, "/api/admin/accounts", map[string]any{
									"username": "member1",
									"password": "NewOwnerPass123!",
								}, adminToken)
								if recreated.Code != http.StatusOK {
									t.Fatalf("recreate returned %d: %s", recreated.Code, recreated.Body.String())
								}
								accountStore.mu.Lock()
								accountStore.db.Scripts["member1"] = StoredScripts{
									Items:    []ScriptBookmark{{ID: "new-owner-item", Name: "New owner", Cmd: "echo new-owner-private-data"}},
									Revision: 1,
								}
								accountStore.mu.Unlock()
							}
						case "revoked":
							loggedOut := performAccountJSON(t, AuthLogout, http.MethodPost, "/api/auth/logout", nil, memberToken)
							if loggedOut.Code != http.StatusOK {
								t.Fatalf("logout returned %d: %s", loggedOut.Code, loggedOut.Body.String())
							}
						case "expired":
							accountStore.mu.Lock()
							session := accountStore.db.Sessions[sessionStorageKey(memberToken)]
							session.ExpiresAt = time.Now().Add(-time.Minute).Unix()
							accountStore.db.Sessions[sessionStorageKey(memberToken)] = session
							accountStore.mu.Unlock()
						}
						accountStore.mu.RLock()
						afterRevocation = cloneAccountDB(accountStore.db)
						accountStore.mu.RUnlock()
					},
				}
				recorder := httptest.NewRecorder()
				context, _ := gin.CreateTestContext(recorder)
				context.Request = httptest.NewRequest(http.MethodPost, "/api/scripts/sync", body)
				context.Request.Header.Set("Content-Type", "application/json")
				context.Request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: memberToken})
				SyncScriptBookmarks(context)
				if afterRevocation.Users == nil {
					t.Fatal("request body was not read after initial authentication")
				}
				if recorder.Code != http.StatusUnauthorized {
					t.Fatalf("sync after %s returned %d: %s", state, recorder.Code, recorder.Body.String())
				}
				assertAccountDBEqual(t, afterRevocation)
			})
		}
	}
}

func TestGatewayAuthPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := installTestAccountStore(t)

	request := func(withSession, withBasic bool) (*httptest.ResponseRecorder, bool) {
		recorder := httptest.NewRecorder()
		context, _ := gin.CreateTestContext(recorder)
		context.Request = httptest.NewRequest(http.MethodGet, "/term", nil)
		if withSession {
			context.Request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
		}
		if withBasic {
			MarkBasicAuthAuthenticated(context)
		}
		allowed := GatewayAuth()(context)
		return recorder, allowed
	}

	t.Setenv("WEBSSH_REQUIRE_ACCOUNT", "")
	if err := os.Unsetenv("WEBSSH_REQUIRE_ACCOUNT"); err != nil {
		t.Fatalf("unset account policy: %v", err)
	}
	if RequireAccount() {
		t.Fatal("missing account policy did not keep guest access enabled")
	}
	if _, allowed := request(false, false); !allowed {
		t.Fatal("default guest gateway request was rejected")
	}

	t.Setenv("WEBSSH_REQUIRE_ACCOUNT", "true")
	if recorder, allowed := request(false, false); allowed || recorder.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous gateway request returned %d", recorder.Code)
	}
	if _, allowed := request(true, false); !allowed {
		t.Fatal("account session gateway request was rejected")
	}
	if _, allowed := request(false, true); !allowed {
		t.Fatal("Basic Auth gateway request was rejected")
	}

	t.Setenv("WEBSSH_REQUIRE_ACCOUNT", "false")
	if _, allowed := request(false, false); !allowed {
		t.Fatal("explicit anonymous gateway request was rejected")
	}

	t.Setenv("WEBSSH_REQUIRE_ACCOUNT", "invalid")
	if !RequireAccount() {
		t.Fatal("invalid account policy unexpectedly enabled guest access")
	}
}

func TestStableScriptBookmarkIDMatchesLegacyShape(t *testing.T) {
	first := stableScriptBookmarkID("重启", "systemctl reboot")
	second := stableScriptBookmarkID("重启", "systemctl reboot")
	if first != second || !strings.HasPrefix(first, "scr_legacy_") || len(first) != len("scr_legacy_")+8 {
		t.Fatalf("unexpected stable script id: %q / %q", first, second)
	}
	if first == stableScriptBookmarkID("重启", "systemctl poweroff") {
		t.Fatal("different commands produced the same deterministic test id")
	}
}

func TestSanitizeScriptBookmarksMakesDuplicateIDsUnique(t *testing.T) {
	items := sanitizeScriptBookmarks([]ScriptBookmark{
		{ID: "same", Name: "one", Cmd: "true"},
		{ID: "same", Name: "two", Cmd: "false"},
		{ID: "same_2", Name: "three", Cmd: "whoami"},
	})
	seen := map[string]bool{}
	for _, item := range items {
		if seen[item.ID] {
			t.Fatalf("duplicate script ID remained: %#v", items)
		}
		seen[item.ID] = true
	}
	if len(items) != 3 || items[0].ID != "same" {
		t.Fatalf("duplicate script IDs were not repaired: %#v", items)
	}
}

func TestEnvironmentAdminResetInvalidatesExistingSessions(t *testing.T) {
	oldHash, err := bcrypt.GenerateFromPassword([]byte("OldPass123!"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	store := &AccountStore{
		path: filepath.Join(t.TempDir(), "webssh-db.json"),
		db: accountDB{
			Users: map[string]StoredUser{
				"admin": {Username: "admin", PasswordHash: string(oldHash), CreatedAt: 1, IsAdmin: true},
			},
			Sessions: map[string]StoredSession{
				"old-admin-session": {Username: "admin", ExpiresAt: time.Now().Add(time.Hour).Unix()},
			},
			Scripts: map[string]StoredScripts{},
		},
	}
	t.Setenv("WEBSSH_ADMIN_USER", "admin")
	t.Setenv("WEBSSH_ADMIN_PASSWORD", "ResetPass123!")
	t.Setenv("WEBSSH_ADMIN_RESET", "true")

	store.mu.Lock()
	err = store.ensureDefaultAdminLocked()
	store.mu.Unlock()
	if err != nil {
		t.Fatalf("environment reset failed: %v", err)
	}
	if len(store.db.Sessions) != 0 {
		t.Fatalf("old administrator sessions remained after environment reset: %#v", store.db.Sessions)
	}
	admin := store.db.Users["admin"]
	if !admin.IsAdmin {
		t.Fatal("reset account lost administrator privileges")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(admin.PasswordHash), []byte("ResetPass123!")); err != nil {
		t.Fatalf("administrator password was not reset: %v", err)
	}
}
func TestAdminPasswordResetInvalidatesUserSessions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := installTestAccountStore(t)
	accountStore.db.Sessions["member-old-session"] = StoredSession{Username: "member1", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	recorder := performAccountJSON(t, AdminUpdateAccount, http.MethodPut, "/api/admin/accounts", map[string]any{
		"username": "member1",
		"password": "NewPass123!",
	}, token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected successful password reset, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if _, ok := accountStore.db.Sessions["member-old-session"]; ok {
		t.Fatal("old member session remained after administrator password reset")
	}
	if _, ok := accountStore.db.Sessions[token]; !ok {
		t.Fatal("administrator session was unexpectedly removed")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(accountStore.db.Users["member1"].PasswordHash), []byte("NewPass123!")); err != nil {
		t.Fatalf("new password hash did not validate: %v", err)
	}
}

func TestAdminCannotDemoteLastAdministrator(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := installTestAccountStore(t)
	recorder := performAccountJSON(t, AdminUpdateAccount, http.MethodPut, "/api/admin/accounts", map[string]any{
		"username": "admin",
		"isAdmin":  false,
	}, token)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when demoting last admin, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if !accountStore.db.Users["admin"].IsAdmin {
		t.Fatal("last administrator was demoted despite protection")
	}
}

func makeAccountStorePersistenceFail(t *testing.T) {
	t.Helper()
	accountStore.path = filepath.Join(t.TempDir(), "missing-parent", "webssh-db.json")
}

func assertAccountDBEqual(t *testing.T, want accountDB) {
	t.Helper()
	if !reflect.DeepEqual(accountStore.db, want) {
		t.Fatalf("account database changed after failed persistence:\n got: %#v\nwant: %#v", accountStore.db, want)
	}
}

func TestStoredFutureTimestampIsClamped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := installTestAccountStore(t)
	now := time.Now().UnixMilli()
	accountStore.db.Scripts["admin"] = StoredScripts{
		Items:     []ScriptBookmark{{Name: "uptime", Cmd: "uptime"}},
		UpdatedAt: now + int64(24*time.Hour/time.Millisecond),
	}

	recorder := performAccountJSON(t, GetScriptBookmarks, http.MethodGet, "/api/scripts", nil, token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected successful script read, got %d: %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Data struct {
			UpdatedAt int64 `json:"updatedAt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.UpdatedAt > time.Now().Add(time.Second).UnixMilli() {
		t.Fatalf("GET returned a future cloud timestamp: %d", response.Data.UpdatedAt)
	}

	recorder = performAccountJSON(t, SyncScriptBookmarks, http.MethodPost, "/api/scripts/sync", map[string]any{
		"mode":      "pull",
		"updatedAt": 0,
	}, token)
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected successful pull, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.UpdatedAt > time.Now().Add(time.Second).UnixMilli() {
		t.Fatalf("sync returned a future cloud timestamp: %d", response.Data.UpdatedAt)
	}
}

func TestFailedPersistenceRollsBackMutations(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("register", func(t *testing.T) {
		t.Setenv("WEBSSH_ALLOW_REGISTRATION", "true")
		installTestAccountStore(t)
		before := cloneAccountDB(accountStore.db)
		makeAccountStorePersistenceFail(t)
		recorder := performAccountJSON(t, AuthRegister, http.MethodPost, "/api/auth/register", map[string]any{
			"username": "newuser",
			"password": "NewPass123!",
		}, "")
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", recorder.Code, recorder.Body.String())
		}
		assertAccountDBEqual(t, before)
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Fatalf("failed registration unexpectedly issued cookies: %#v", cookies)
		}
	})

	t.Run("login", func(t *testing.T) {
		installTestAccountStore(t)
		hash, err := bcrypt.GenerateFromPassword([]byte("AdminPass123!"), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		admin := accountStore.db.Users["admin"]
		admin.PasswordHash = string(hash)
		accountStore.db.Users["admin"] = admin
		before := cloneAccountDB(accountStore.db)
		makeAccountStorePersistenceFail(t)
		recorder := performAccountJSON(t, AuthLogin, http.MethodPost, "/api/auth/login", map[string]any{
			"username": "admin",
			"password": "AdminPass123!",
		}, "")
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", recorder.Code, recorder.Body.String())
		}
		assertAccountDBEqual(t, before)
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Fatalf("failed login unexpectedly issued cookies: %#v", cookies)
		}
	})

	t.Run("change password", func(t *testing.T) {
		installTestAccountStore(t)
		hash, err := bcrypt.GenerateFromPassword([]byte("OldPass123!"), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		member := accountStore.db.Users["member1"]
		member.PasswordHash = string(hash)
		accountStore.db.Users["member1"] = member
		memberToken := "member-session"
		accountStore.db.Sessions[memberToken] = StoredSession{Username: "member1", ExpiresAt: time.Now().Add(time.Hour).Unix()}
		accountStore.db.Sessions["member-other"] = StoredSession{Username: "member1", ExpiresAt: time.Now().Add(time.Hour).Unix()}
		before := cloneAccountDB(accountStore.db)
		makeAccountStorePersistenceFail(t)
		recorder := performAccountJSON(t, AuthChangePassword, http.MethodPost, "/api/auth/password", map[string]any{
			"oldPassword": "OldPass123!",
			"newPassword": "NewPass123!",
		}, memberToken)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", recorder.Code, recorder.Body.String())
		}
		assertAccountDBEqual(t, before)
	})

	t.Run("admin create", func(t *testing.T) {
		token := installTestAccountStore(t)
		before := cloneAccountDB(accountStore.db)
		makeAccountStorePersistenceFail(t)
		recorder := performAccountJSON(t, AdminCreateAccount, http.MethodPost, "/api/admin/accounts", map[string]any{
			"username": "newmember",
			"password": "NewPass123!",
		}, token)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", recorder.Code, recorder.Body.String())
		}
		assertAccountDBEqual(t, before)
	})

	t.Run("admin update", func(t *testing.T) {
		token := installTestAccountStore(t)
		accountStore.db.Sessions["member-old"] = StoredSession{Username: "member1", ExpiresAt: time.Now().Add(time.Hour).Unix()}
		before := cloneAccountDB(accountStore.db)
		makeAccountStorePersistenceFail(t)
		recorder := performAccountJSON(t, AdminUpdateAccount, http.MethodPut, "/api/admin/accounts", map[string]any{
			"username": "member1",
			"password": "NewPass123!",
			"isAdmin":  true,
		}, token)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", recorder.Code, recorder.Body.String())
		}
		assertAccountDBEqual(t, before)
	})

	t.Run("admin delete", func(t *testing.T) {
		token := installTestAccountStore(t)
		accountStore.db.Sessions["member-old"] = StoredSession{Username: "member1", ExpiresAt: time.Now().Add(time.Hour).Unix()}
		accountStore.db.Scripts["member1"] = StoredScripts{Items: []ScriptBookmark{{Name: "test", Cmd: "true"}}, UpdatedAt: 1}
		accountStore.db.Shares[shareStorageKey("member-share-token")] = StoredShare{Version: shareSchemaVersion, Owner: "member1", ExpiresAt: time.Now().Add(time.Hour).Unix()}
		before := cloneAccountDB(accountStore.db)
		makeAccountStorePersistenceFail(t)
		recorder := performAccountJSON(t, AdminDeleteAccount, http.MethodDelete, "/api/admin/accounts/member1", map[string]any{}, token)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", recorder.Code, recorder.Body.String())
		}
		assertAccountDBEqual(t, before)
	})

	t.Run("logout", func(t *testing.T) {
		token := installTestAccountStore(t)
		before := cloneAccountDB(accountStore.db)
		makeAccountStorePersistenceFail(t)
		recorder := performAccountJSON(t, AuthLogout, http.MethodPost, "/api/auth/logout", map[string]any{}, token)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", recorder.Code, recorder.Body.String())
		}
		assertAccountDBEqual(t, before)
		if cookies := recorder.Result().Cookies(); len(cookies) != 0 {
			t.Fatalf("failed logout unexpectedly cleared cookies: %#v", cookies)
		}
	})
	t.Run("bookmark sync", func(t *testing.T) {
		token := installTestAccountStore(t)
		accountStore.db.Scripts["admin"] = StoredScripts{Items: []ScriptBookmark{{Name: "old", Cmd: "old"}}, UpdatedAt: 1}
		before := cloneAccountDB(accountStore.db)
		makeAccountStorePersistenceFail(t)
		recorder := performAccountJSON(t, SyncScriptBookmarks, http.MethodPost, "/api/scripts/sync", map[string]any{
			"mode":      "push",
			"updatedAt": time.Now().UnixMilli(),
			"scripts":   []ScriptBookmark{{Name: "new", Cmd: "new"}},
		}, token)
		if recorder.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500, got %d: %s", recorder.Code, recorder.Body.String())
		}
		assertAccountDBEqual(t, before)
	})
}

func TestAccountStoreRecoversBackupAndReplacesExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "webssh-db.json")
	backupDB := accountDB{
		Users: map[string]StoredUser{
			"admin": {Username: "admin", PasswordHash: "hash", CreatedAt: 1, IsAdmin: true},
		},
		Sessions: map[string]StoredSession{},
		Scripts:  map[string]StoredScripts{},
	}
	b, err := json.Marshal(backupDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".bak", b, 0600); err != nil {
		t.Fatal(err)
	}

	store := &AccountStore{path: path}
	if err := store.load(); err != nil {
		t.Fatalf("failed to recover backup: %v", err)
	}
	if _, ok := store.db.Users["admin"]; !ok {
		t.Fatalf("backup user was not recovered: %#v", store.db.Users)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("recovered database file is missing: %v", err)
	}

	store.mu.Lock()
	store.db.Users["member1"] = StoredUser{Username: "member1", PasswordHash: "hash2", CreatedAt: 2}
	if err := store.saveLocked(); err != nil {
		store.mu.Unlock()
		t.Fatalf("failed to replace existing database: %v", err)
	}
	store.mu.Unlock()
	if _, err := os.Stat(path + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup should be removed after successful replacement, got: %v", err)
	}

	reloaded := &AccountStore{path: path}
	if err := reloaded.load(); err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.db.Users["member1"]; !ok {
		t.Fatalf("replacement data was not persisted: %#v", reloaded.db.Users)
	}
}

func TestRegistrationDisabledByEnvironment(t *testing.T) {
	t.Setenv("WEBSSH_ALLOW_REGISTRATION", "false")
	installTestAccountStore(t)
	recorder := performAccountJSON(t, AuthRegister, http.MethodPost, "/api/auth/register", map[string]any{
		"username": "newuser",
		"password": "NewPass123!",
	}, "")
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("disabled registration returned %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestLoginPreservesPasswordWhitespace(t *testing.T) {
	installTestAccountStore(t)
	password := "  Secret7  "
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	user := accountStore.db.Users["member1"]
	user.PasswordHash = string(hash)
	accountStore.db.Users["member1"] = user
	recorder := performAccountJSON(t, AuthLogin, http.MethodPost, "/api/auth/login", map[string]any{
		"username": "member1",
		"password": password,
	}, "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("password containing edge spaces failed: %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestSessionLimitEvictsOldestSession(t *testing.T) {
	t.Setenv("WEBSSH_MAX_SESSIONS_PER_USER", "2")
	installTestAccountStore(t)
	accountStore.db.Sessions = map[string]StoredSession{
		"oldest": {Username: "member1", ExpiresAt: time.Now().Add(time.Hour).Unix()},
		"newer":  {Username: "member1", ExpiresAt: time.Now().Add(2 * time.Hour).Unix()},
	}
	accountStore.mu.Lock()
	_, _, err := createLoginSession("member1")
	accountStore.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := accountStore.db.Sessions["oldest"]; exists {
		t.Fatal("oldest session was not evicted")
	}
	count := 0
	for _, session := range accountStore.db.Sessions {
		if session.Username == "member1" {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("active session count = %d, want 2", count)
	}
}

func TestLoginSessionsAreStoredByHash(t *testing.T) {
	installTestAccountStore(t)
	accountStore.db.Sessions = map[string]StoredSession{}
	accountStore.mu.Lock()
	token, _, err := createLoginSession("member1")
	accountStore.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := accountStore.db.Sessions[token]; exists {
		t.Fatal("raw login token was persisted as the session map key")
	}
	if _, exists := accountStore.db.Sessions[sessionStorageKey(token)]; !exists {
		t.Fatal("hashed login token was not persisted")
	}

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	context.Request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	if username, ok := currentAccount(context); !ok || username != "member1" {
		t.Fatalf("hashed session did not authenticate: username=%q ok=%v", username, ok)
	}
}

func TestStoredSessionHashCannotAuthenticateOrLogout(t *testing.T) {
	installTestAccountStore(t)
	token := createAccountSessionForTest(t, "admin")
	storedHash := sessionStorageKey(token)
	recorder := performAccountJSON(t, AdminListAccounts, http.MethodGet, "/api/admin/accounts", nil, storedHash)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("stored session hash authenticated: %d %s", recorder.Code, recorder.Body.String())
	}
	logout := performAccountJSON(t, AuthLogout, http.MethodPost, "/api/auth/logout", nil, storedHash)
	if logout.Code != http.StatusOK {
		t.Fatalf("logout returned %d: %s", logout.Code, logout.Body.String())
	}
	accountStore.mu.RLock()
	valid := accountStore.sessionMatchesAccountLocked(token, "admin")
	accountStore.mu.RUnlock()
	if !valid {
		t.Fatal("stored session hash revoked the original session")
	}
}

func TestSessionMigrationRemovesPlaintextKeys(t *testing.T) {
	token := strings.Repeat("a", 64)
	store := &AccountStore{db: accountDB{
		Users: map[string]StoredUser{"member1": {Username: "member1"}},
		Sessions: map[string]StoredSession{
			token: {Username: "member1", ExpiresAt: time.Now().Add(time.Hour).Unix()},
		},
		Scripts: map[string]StoredScripts{},
	}}
	store.mu.Lock()
	defer store.mu.Unlock()
	if !store.sessionMatchesAccountLocked(token, "member1") {
		t.Fatal("legacy session did not authenticate before migration")
	}
	store.migrateSessionKeysLocked()
	if _, exists := store.db.Sessions[token]; exists {
		t.Fatal("legacy plaintext session key remained after migration")
	}
	if _, exists := store.db.Sessions[sessionStorageKey(token)]; !exists {
		t.Fatal("migrated hashed session key was not created")
	}
	if !store.sessionMatchesAccountLocked(token, "member1") {
		t.Fatal("legacy session did not authenticate after migration")
	}
	if store.sessionMatchesAccountLocked(sessionStorageKey(token), "member1") {
		t.Fatal("migrated session hash authenticated without the original token")
	}
}

func TestUpdaterContainerNameValidation(t *testing.T) {
	for _, name := range []string{"webssh-updater-1", "webssh-updater-123456789"} {
		if !updaterRule.MatchString(name) {
			t.Fatalf("valid updater name rejected: %q", name)
		}
	}
	for _, name := range []string{"webssh", "webssh-updater-", "webssh-updater-1;rm", "other-updater-1"} {
		if updaterRule.MatchString(name) {
			t.Fatalf("invalid updater name accepted: %q", name)
		}
	}
}

func TestAccountPasswordByteLimit(t *testing.T) {
	tests := []struct {
		name     string
		password string
		wantMsg  string
	}{
		{name: "72 ASCII bytes accepted", password: strings.Repeat("a", 72)},
		{name: "73 ASCII bytes rejected", password: strings.Repeat("a", 73), wantMsg: "密码不能超过 72 个 UTF-8 字节"},
		{name: "72 UTF-8 bytes accepted", password: strings.Repeat("密", 24)},
		{name: "75 UTF-8 bytes rejected", password: strings.Repeat("密", 25), wantMsg: "密码不能超过 72 个 UTF-8 字节"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := validatePassword(test.password); got != test.wantMsg {
				t.Fatalf("validatePassword() = %q, want %q", got, test.wantMsg)
			}
		})
	}
}

func TestRegistrationRejectsPasswordOverBcryptLimit(t *testing.T) {
	t.Setenv("WEBSSH_ALLOW_REGISTRATION", "true")
	installTestAccountStore(t)
	recorder := performAccountJSON(t, AuthRegister, http.MethodPost, "/api/auth/register", map[string]any{
		"username": "newuser",
		"password": strings.Repeat("a", 73),
	}, "")
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("oversized password returned %d: %s", recorder.Code, recorder.Body.String())
	}
}

func TestDummyPasswordHashIsValid(t *testing.T) {
	if _, err := bcrypt.Cost(dummyPasswordHash); err != nil {
		t.Fatalf("dummy password hash is invalid: %v", err)
	}
}

func TestUnknownSessionCookieDoesNotRewriteAccountDatabase(t *testing.T) {
	gin.SetMode(gin.TestMode)
	original := accountStore
	path := filepath.Join(t.TempDir(), "webssh-db.json")
	const sentinel = "database-must-not-be-rewritten"
	if err := os.WriteFile(path, []byte(sentinel), 0600); err != nil {
		t.Fatal(err)
	}
	accountStore = &AccountStore{
		path: path,
		db: accountDB{
			Users: map[string]StoredUser{
				"admin": {Username: "admin", PasswordHash: "unused", IsAdmin: true},
			},
			Sessions: map[string]StoredSession{},
			Scripts:  map[string]StoredScripts{},
		},
	}
	t.Cleanup(func() { accountStore = original })

	contextRecorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(contextRecorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	context.Request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "forged-session-token"})
	if username, ok := currentAccount(context); ok || username != "" {
		t.Fatalf("forged session unexpectedly authenticated as %q", username)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != sentinel {
		t.Fatalf("forged session rewrote account database: %q", data)
	}

	logoutRecorder := httptest.NewRecorder()
	logoutContext, _ := gin.CreateTestContext(logoutRecorder)
	logoutContext.Request = httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	logoutContext.Request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "another-forged-token"})
	AuthLogout(logoutContext)
	if logoutRecorder.Code != http.StatusOK {
		t.Fatalf("logout with an unknown token returned %d: %s", logoutRecorder.Code, logoutRecorder.Body.String())
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != sentinel {
		t.Fatalf("logout with unknown token rewrote account database: %q", data)
	}
}

func TestExpiredSessionCleanupRollsBackWhenSaveFails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	original := accountStore
	const token = "expired-session"
	accountStore = &AccountStore{
		path: filepath.Join(t.TempDir(), "missing", "webssh-db.json"),
		db: accountDB{
			Users: map[string]StoredUser{
				"admin": {Username: "admin", PasswordHash: "unused", IsAdmin: true},
			},
			Sessions: map[string]StoredSession{
				token: {Username: "admin", ExpiresAt: time.Now().Add(-time.Hour).Unix()},
			},
			Scripts: map[string]StoredScripts{},
		},
	}
	t.Cleanup(func() { accountStore = original })

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	context.Request.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
	if _, ok := currentAccount(context); ok {
		t.Fatal("expired session unexpectedly authenticated")
	}
	accountStore.mu.Lock()
	_, restored := accountStore.db.Sessions[token]
	accountStore.mu.Unlock()
	if !restored {
		t.Fatal("expired session cleanup was not rolled back after persistence failure")
	}
}
