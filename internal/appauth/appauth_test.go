package appauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testKey(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func TestJWT(t *testing.T) {
	key, block := testKey(t)
	now := time.Unix(1_800_000_000, 0)
	token, err := JWT(1234, block, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", token)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]int64
	json.Unmarshal(payload, &claims)
	if claims["iss"] != 1234 || claims["iat"] != now.Unix()-60 || claims["exp"] != now.Unix()+540 {
		t.Fatalf("claims %v", claims)
	}
	signature, _ := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature); err != nil {
		t.Fatalf("signature: %v", err)
	}
	if _, err := JWT(1, []byte("not a key"), now); err == nil {
		t.Fatal("a bad key must fail")
	}
}

// fakeGitHub answers the App endpoints: one installation on o/installed.
func fakeGitHub(t *testing.T, minted *atomic.Int32, scoped *atomic.Value) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		switch {
		case r.URL.Path == "/repos/o/installed/installation" && strings.HasPrefix(auth, "Bearer ey"):
			w.Write([]byte(`{"id":55,"permissions":{"contents":"write","pull_requests":"write","issues":"write"}}`))
		case r.URL.Path == "/app/installations/55/access_tokens" && r.Method == http.MethodPost:
			var body struct {
				Repositories []string `json:"repositories"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			scoped.Store(strings.Join(body.Repositories, ","))
			n := minted.Add(1)
			fmt.Fprintf(w, `{"token":"ghs_%d","expires_at":%q}`, n, time.Now().Add(time.Hour).Format(time.RFC3339))
		case r.URL.Path == "/repos/o/installed/issues/1" && auth == "Bearer ghs_1":
			w.Write([]byte(`{"number":1,"title":"hi"}`))
		case r.URL.Path == "/app/hook/deliveries":
			if r.URL.Query().Get("cursor") == "" {
				w.Header().Set("Link", fmt.Sprintf(`<%s/app/hook/deliveries?per_page=100&cursor=b>; rel="next"`, server.URL))
				w.Write([]byte(`[{"id":3,"guid":"c","delivered_at":"2026-12-12T10:00:00Z","status_code":202},{"id":2,"guid":"b","delivered_at":"2026-12-12T09:00:00Z","status_code":502}]`))
				return
			}
			w.Write([]byte(`[{"id":1,"guid":"a","delivered_at":"2026-12-12T08:00:00Z","status_code":202},{"id":0,"guid":"z","delivered_at":"2026-12-11T08:00:00Z","status_code":202}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestInstallationTokensAreScopedAndKept(t *testing.T) {
	_, block := testKey(t)
	var minted atomic.Int32
	var scoped atomic.Value
	server := fakeGitHub(t, &minted, &scoped)
	app := &App{ID: 1, Key: block, API: server.URL}
	client := app.Repo("o/installed")
	ctx := context.Background()
	for range 3 {
		if _, err := client.Issue(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	if minted.Load() != 1 {
		t.Fatalf("minted %d tokens; one is kept until it nearly expires", minted.Load())
	}
	if scoped.Load() != "installed" {
		t.Fatalf("token scoped to %q, want only the repository", scoped.Load())
	}
	if _, err := app.Token(ctx, "o/other"); err == nil || !strings.Contains(err.Error(), "not installed on o/other") {
		t.Fatalf("other repo: %v", err)
	}
	installed, granted, err := app.Installation(ctx, "o/installed")
	if err != nil || !installed || granted["issues"] != "write" {
		t.Fatalf("installation %v %v %v", installed, granted, err)
	}
}

func TestDeliveriesFollowsCursorsUntilSince(t *testing.T) {
	_, block := testKey(t)
	var minted atomic.Int32
	var scoped atomic.Value
	server := fakeGitHub(t, &minted, &scoped)
	app := &App{ID: 1, Key: block, API: server.URL}
	deliveries, err := app.Deliveries(context.Background(), time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var guids []string
	for _, delivery := range deliveries {
		guids = append(guids, delivery.GUID)
	}
	if strings.Join(guids, ",") != "c,b,a" {
		t.Fatalf("deliveries %v", guids)
	}
	if deliveries[1].OK() || !deliveries[0].OK() {
		t.Fatalf("OK: %+v", deliveries)
	}
}
