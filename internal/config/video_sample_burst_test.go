package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// video.sample_burst (F3): lấy mẫu infer_fps / gesture theo tốc độ trung bình, bù tối đa N frame nguồn gửi dồn.
func TestVideoSampleBurst_Default(t *testing.T) {
	cfg := Default()
	if cfg.Video.SampleBurst != 2 || cfg.ToCoordinatorConfig().VideoSampleBurst != 2 {
		t.Fatalf("sample_burst = %d, coordinator %d; want 2", cfg.Video.SampleBurst, cfg.ToCoordinatorConfig().VideoSampleBurst)
	}
}

func TestVideoSampleBurst_Load(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    int
		wantErr bool
	}{
		{"1", 1, false}, {"8", 8, false}, {"0", 0, true}, {"9", 0, true}, {"-1", 0, true},
	} {
		cfg, err := Load(writeTemp(t, videoJitterBaseYAML+"  sample_burst: "+tc.value+"\n"))
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), "video.sample_burst must be 1..8") {
				t.Errorf("sample_burst %s: err %v, want range error", tc.value, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.ToCoordinatorConfig().VideoSampleBurst; got != tc.want {
			t.Errorf("sample_burst %s: coordinator %d, want %d", tc.value, got, tc.want)
		}
	}
}

// Các config video mẫu ghi rõ video.sample_burst: 2 để vận hành thấy và chỉnh được.
func TestVideoSampleBurst_RepoConfigs(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "..", "config")
	for _, name := range []string{"gateway-video-ims.yaml", "gateway-video-services.yaml", "gateway-video-workers.yaml",
		"gateway-video-engine.yaml", "gateway-video-external.yaml", "gateway-mock-video.yaml"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var raw struct {
			Video map[string]any `yaml:"video"`
		}
		if err := yaml.Unmarshal(data, &raw); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if v := raw.Video["sample_burst"]; v != 2 {
			t.Errorf("%s: video.sample_burst = %v, want 2", name, v)
		}
		if _, err := Load(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Review F3 #4: video tắt thì video.sample_burst không dùng, không chặn gateway khởi động (như video.jitter).
func TestVideoSampleBurst_IgnoredWhenVideoDisabled(t *testing.T) {
	if _, err := Load(writeTemp(t, "video:\n  enabled: false\n  sample_burst: 0\n")); err != nil {
		t.Fatalf("video tắt, sample_burst 0: %v", err)
	}
}
