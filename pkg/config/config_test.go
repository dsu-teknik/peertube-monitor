package config

import (
    "encoding/json"
    "strings"
    "testing"
)

var (
    testCategories = map[string]string{"1": "Music", "5": "Sports"}
    testLicences   = map[string]string{"1": "Attribution", "7": "Public Domain Dedication"}
    testPrivacies  = map[string]string{"1": "Public", "2": "Unlisted", "3": "Private"}
)

func parseDefaults(t *testing.T, defaults string) *Config {
    t.Helper()
    var cfg Config
    if err := json.Unmarshal([]byte(`{"peertube":{"defaults":`+defaults+`}}`), &cfg); err != nil {
        t.Fatal(err)
    }
    return &cfg
}

func TestResolveMetadataAcceptsNamesAndIDs(t *testing.T) {
    cfg := parseDefaults(t, `{"category":"sports","licence":7,"privacy":"Public"}`)

    if err := cfg.ResolveMetadata(testCategories, testLicences, testPrivacies); err != nil {
        t.Fatal(err)
    }

    d := cfg.PeerTube.Defaults
    if d.Category != 5 || d.Licence != 7 || d.Privacy != 1 {
        t.Errorf("got category=%d licence=%d privacy=%d, want 5, 7, 1", d.Category, d.Licence, d.Privacy)
    }
}

func TestResolveMetadataLeavesAbsentFieldsUnset(t *testing.T) {
    cfg := parseDefaults(t, `{"category":"Music","licence":null}`)

    if err := cfg.ResolveMetadata(testCategories, testLicences, testPrivacies); err != nil {
        t.Fatal(err)
    }

    d := cfg.PeerTube.Defaults
    if d.Category != 1 || d.Licence != 0 || d.Privacy != 0 {
        t.Errorf("got category=%d licence=%d privacy=%d, want 1, 0, 0", d.Category, d.Licence, d.Privacy)
    }
}

func TestResolveMetadataRejectsUnknownValues(t *testing.T) {
    tests := []struct {
        name     string
        defaults string
        want     []string
    }{
        {"unknown name", `{"category":"Sport","privacy":"Public"}`, []string{"category", `"Sport"`, `5="Sports"`}},
        {"unknown ID", `{"licence":99,"privacy":"Public"}`, []string{"licence", "99", `7="Public Domain Dedication"`}},
        {"wrong type", `{"privacy":true}`, []string{"privacy", "must be string or integer", `Available options: [3="Private", 1="Public", 2="Unlisted"]`}},
    }
    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            cfg := parseDefaults(t, tt.defaults)

            err := cfg.ResolveMetadata(testCategories, testLicences, testPrivacies)
            if err == nil {
                t.Fatal("expected an error")
            }
            for _, want := range tt.want {
                if !strings.Contains(err.Error(), want) {
                    t.Errorf("error %q does not mention %s", err, want)
                }
            }
            d := cfg.PeerTube.Defaults
            if d.Category != 0 || d.Licence != 0 || d.Privacy != 0 {
                t.Errorf("failed resolution stored values: category=%d licence=%d privacy=%d", d.Category, d.Licence, d.Privacy)
            }
        })
    }
}
