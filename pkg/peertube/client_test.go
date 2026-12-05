package peertube

import (
    "errors"
    "fmt"
    "net/http"
    "net/http/httptest"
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
