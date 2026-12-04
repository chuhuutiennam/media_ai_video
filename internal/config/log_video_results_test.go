package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"media-ai-gateway/internal/result"
)

// log.video_results: log Debug kết quả AI video gateway nhận (mask, gesture) và bản tin HTTP/2
// gửi MF của kết quả đó, lấy mẫu every_n theo stream. Mặc định tắt (every_n 0).
func TestLogVideoResults_Default(t *testing.T) {
	cfg := Default()
	v := cfg.Log.VideoResults
	if v.EveryN != 0 || !v.HTTP || v.HTTPBody != "compact" || v.HTTPBodyMaxBytes != 4096 {
		t.Fatalf("default log.video_results = %+v; want every_n 0, http true, http_body compact, http_body_max_bytes 4096", v)
	}
	if got := cfg.ToVideoAIConfig().ResultLogEveryN; got != 0 {
		t.Fatalf("video AI ResultLogEveryN = %d, want 0", got)
	}
	if got := cfg.ToCoordinatorConfig().CallbackHTTPLog; got.Enabled {
		t.Fatalf("callback HTTP log enabled by default: %+v", got)
	}
}

func TestLogVideoResults_Load(t *testing.T) {
	cfg, err := Load(writeTemp(t, "log:\n  video_results:\n    every_n: 15\n    http_body: full\n    http_body_max_bytes: 512\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.ToVideoAIConfig().ResultLogEveryN; got != 15 {
		t.Fatalf("video AI ResultLogEveryN = %d, want 15", got)
	}
	want := result.HTTPLogConfig{Enabled: true, Body: "full", BodyMaxBytes: 512}
	if got := cfg.ToCoordinatorConfig().CallbackHTTPLog; got != want {
		t.Fatalf("callback HTTP log = %+v, want %+v (http mặc định true được giữ)", got, want)
	}
}

// Log HTTP chỉ có ý nghĩa với kết quả được chọn mẫu: every_n 0 thì tắt dù http: true; http: false thì tắt dù every_n 1.
func TestLogVideoResults_HTTPFollowsSampling(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want bool
	}{
		{"    every_n: 0\n    http: true\n", false},
		{"    every_n: 1\n    http: false\n", false},
		{"    every_n: 1\n    http: true\n", true},
	} {
		cfg, err := Load(writeTemp(t, "log:\n  video_results:\n"+tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.ToCoordinatorConfig().CallbackHTTPLog.Enabled; got != tc.want {
			t.Errorf("%q: callback HTTP log enabled = %v, want %v", tc.yaml, got, tc.want)
		}
	}
}

func TestLogVideoResults_Invalid(t *testing.T) {
	for _, tc := range []struct{ yaml, wantErr string }{
		{"    every_n: -1\n", "log.video_results.every_n must be >= 0"},
		{"    http_body: xml\n", "log.video_results.http_body must be none, compact or full"},
		{"    http_body: full\n    http_body_max_bytes: 0\n", "log.video_results.http_body_max_bytes must be >= 1 when http_body is full"},
	} {
		_, err := Load(writeTemp(t, "log:\n  video_results:\n"+tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%q: err %v, want %q", tc.yaml, err, tc.wantErr)
		}
	}
}

// Các config video mẫu ghi rõ log.video_results (every_n 0 = tắt, http_body compact) để vận hành thấy và bật được.
func TestLogVideoResults_RepoConfigs(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "..", "config")
	for _, name := range []string{"gateway-video-ims.yaml", "gateway-video-services.yaml", "gateway-video-workers.yaml",
		"gateway-video-engine.yaml", "gateway-video-external.yaml", "gateway-mock-video.yaml"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var raw struct {
			Log struct {
				VideoResults map[string]any `yaml:"video_results"`
			} `yaml:"log"`
		}
		if err := yaml.Unmarshal(data, &raw); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		v := raw.Log.VideoResults
		if v["every_n"] != 0 || v["http"] != true || v["http_body"] != "compact" || v["http_body_max_bytes"] != 4096 {
			t.Errorf("%s: log.video_results = %v, want every_n 0, http true, http_body compact, http_body_max_bytes 4096", name, v)
		}
		if _, err := Load(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
