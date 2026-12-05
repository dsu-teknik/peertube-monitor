package peertube

import (
    "errors"
    "fmt"
    "net/http"
    "net/http/httptest"
    "sync"
    "sync/atomic"
    "testing"
)

func TestAuthenticateDistinguishesRejectionFromUnreachable(t *testing.T) {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        switch r.URL.Path {
        case "/api/v1/oauth-clients/local":
            fmt.Fprint(w, `{"client_id":"id","client_secret":"secret"}`)
        default:
            http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
        }
    }))

    err := NewClient(srv.URL, "user", "wrong").Authenticate()
    if !errors.Is(err, ErrAuthRejected) {
        t.Errorf("rejected login: error = %v, want ErrAuthRejected", err)
    }

    srv.Close()
    err = NewClient(srv.URL, "user", "pass").Authenticate()
    if err == nil || errors.Is(err, ErrAuthRejected) {
        t.Errorf("unreachable server: error = %v, want a non-rejection error", err)
    }
}

// countingAuthServer issues a new token per login and serves /users/me,
// counting the logins.
func countingAuthServer(t *testing.T, logins *atomic.Int32) *httptest.Server {
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        switch r.URL.Path {
        case "/api/v1/oauth-clients/local":
            fmt.Fprint(w, `{"client_id":"id","client_secret":"secret"}`)
        case "/api/v1/users/token":
            fmt.Fprintf(w, `{"access_token":"token-%d"}`, logins.Add(1))
        case "/api/v1/users/me":
            fmt.Fprint(w, `{"videoChannels":[{"id":7}]}`)
        default:
            http.NotFound(w, r)
        }
    }))
    t.Cleanup(srv.Close)
    return srv
}

func TestConcurrentCallersLogInOnce(t *testing.T) {
    var logins atomic.Int32
    c := NewClient(countingAuthServer(t, &logins).URL, "user", "pass")

    var wg sync.WaitGroup
    for i := 0; i < 8; i++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            if _, err := c.GetUserChannel(); err != nil {
                t.Error(err)
            }
        }()
    }
    wg.Wait()

    if n := logins.Load(); n != 1 {
        t.Errorf("logged in %d times, want 1", n)
    }
}

func TestConcurrentReauthenticationLogsInOnce(t *testing.T) {
    var logins atomic.Int32
    c := NewClient(countingAuthServer(t, &logins).URL, "user", "pass")
    if err := c.Authenticate(); err != nil {
        t.Fatal(err)
    }
    stale := c.currentToken()

    // Several requests rejected with the same token each ask for a new one
    var wg sync.WaitGroup
    for i := 0; i < 8; i++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            if err := c.reauthenticate(stale); err != nil {
                t.Error(err)
            }
        }()
    }
    wg.Wait()

    if n := logins.Load(); n != 2 {
        t.Errorf("logged in %d times, want 2 (initial + one re-authentication)", n)
    }
    if got := c.currentToken(); got != "token-2" {
        t.Errorf("token = %q, want token-2", got)
    }
}

func TestGetUserChannelReauthenticatesOnUnauthorized(t *testing.T) {
    var logins atomic.Int32
    srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        switch r.URL.Path {
        case "/api/v1/oauth-clients/local":
            fmt.Fprint(w, `{"client_id":"id","client_secret":"secret"}`)
        case "/api/v1/users/token":
            fmt.Fprintf(w, `{"access_token":"token-%d"}`, logins.Add(1))
        case "/api/v1/users/me":
            if r.Header.Get("Authorization") != "Bearer token-1" {
                http.Error(w, "token expired", http.StatusUnauthorized)
                return
            }
            fmt.Fprint(w, `{"videoChannels":[{"id":7}]}`)
        default:
            http.NotFound(w, r)
        }
    }))
    t.Cleanup(srv.Close)

    c := NewClient(srv.URL, "user", "pass")
    c.token = "expired-token"
    id, err := c.GetUserChannel()
    if err != nil {
        t.Fatal(err)
    }
    if id != 7 {
        t.Errorf("channel = %d, want 7", id)
    }
    if n := logins.Load(); n != 1 {
        t.Errorf("logged in %d times, want 1", n)
    }
}
