package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"gopkg.in/yaml.v3"
)

// video.rtp_compat: chịu nguồn RTP không theo RFC 6184 (MF: timestamp luôn 0, không marker). Mặc định bật.
func TestVideoRTPCompat_Defaults(t *testing.T) {
	cfg := Default()
	if want := (VideoRTPCompatSection{InferFrameBoundary: true, ArrivalTimestamp: true, MergeParameterSets: true}); cfg.Video.RTPCompat != want {
		t.Fatalf("defaults = %+v, want %+v", cfg.Video.RTPCompat, want)
	}
	if cc := cfg.ToCoordinatorConfig(); cc.VideoDisableFrameBoundaryInference || cc.VideoDisableArrivalTimestamps || cc.VideoDisableParamSetMerge {
		t.Fatalf("coordinator: disable inference %v, disable arrival %v, disable param-set merge %v; want all false",
			cc.VideoDisableFrameBoundaryInference, cc.VideoDisableArrivalTimestamps, cc.VideoDisableParamSetMerge)
	}
}

func TestVideoRTPCompat_Disable(t *testing.T) {
	for _, tc := range []struct {
		yaml                             string
		disableInfer, noArrival, noMerge bool
	}{
		{"  rtp_compat:\n    infer_frame_boundary: false\n", true, false, false},
		{"  rtp_compat:\n    arrival_timestamp: false\n", false, true, false},
		{"  rtp_compat:\n    merge_parameter_sets: false\n", false, false, true},
		{"  rtp_compat:\n    infer_frame_boundary: false\n    arrival_timestamp: false\n    merge_parameter_sets: false\n", true, true, true},
	} {
		cfg, err := Load(writeTemp(t, videoJitterBaseYAML+tc.yaml))
		if err != nil {
			t.Fatal(err)
		}
		cc := cfg.ToCoordinatorConfig()
		if cc.VideoDisableFrameBoundaryInference != tc.disableInfer || cc.VideoDisableArrivalTimestamps != tc.noArrival ||
			cc.VideoDisableParamSetMerge != tc.noMerge {
			t.Errorf("%q: disable inference %v, disable arrival %v, disable merge %v; want %v, %v, %v", tc.yaml,
				cc.VideoDisableFrameBoundaryInference, cc.VideoDisableArrivalTimestamps, cc.VideoDisableParamSetMerge,
				tc.disableInfer, tc.noArrival, tc.noMerge)
		}
	}
}

// Các config video mẫu ghi rõ video.rtp_compat (cả ba khoá, bật) để vận hành thấy và tắt được.
func TestVideoRTPCompat_RepoConfigs(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "..", "config")
	for _, name := range []string{"gateway-video-ims.yaml", "gateway-video-services.yaml", "gateway-video-workers.yaml",
		"gateway-video-engine.yaml", "gateway-video-external.yaml", "gateway-mock-video.yaml"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var raw struct {
			Video struct {
				RTPCompat map[string]any `yaml:"rtp_compat"`
			} `yaml:"video"`
		}
		if err := yaml.Unmarshal(data, &raw); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c := raw.Video.RTPCompat; c["infer_frame_boundary"] != true || c["arrival_timestamp"] != true || c["merge_parameter_sets"] != true {
			t.Errorf("%s: video.rtp_compat = %v, want infer_frame_boundary, arrival_timestamp, merge_parameter_sets: true", name, c)
		}
	}
}
