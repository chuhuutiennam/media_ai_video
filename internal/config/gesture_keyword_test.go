package config

import (
	"fmt"
	"testing"

	"media-ai-gateway/internal/result"
)

func TestGestureKeywordConfigDefaultsOverridesAndValidation(t *testing.T) {
	cfg, err := Load(writeTemp(t, `callback:
  gesture_keywords:
    mode: keyword
    base_url: http://127.0.0.1:9999
    mapping:
      Thumb_Up: {topic_label: EMOTION, topic_info: congrat}
`))
	if err != nil {
		t.Fatal(err)
	}
	k := cfg.ToCoordinatorConfig().GestureKeywords
	if len(k.Mapping) != 8 || k.Mapping["Wave"].TopicInfo != "congrat" || k.Mapping["Thumb_Up"].TopicInfo != "congrat" || k.Mode != "keyword" {
		t.Fatalf("default mapping or override lost: %+v", k)
	}
	for _, invalid := range []string{
		"mode: typo", "base_url: ftp://mf", "base_url: http://mf/results", "cache_size: -1", "cache_size: 0",
		"open_palm_min_score: .nan", "open_palm_hold_ms: -1", "mapping: {Wave: {topic_info: ''}}",
		"mapping: {None: {topic_label: EMOTION, topic_info: none}}",
	} {
		if _, err := Load(writeTemp(t, "callback:\n  gesture_keywords:\n    "+invalid+"\n")); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
	if Default().Callback.GestureKeywords.Mode != "legacy" {
		t.Fatal("legacy default changed")
	}
	profile, err := Load("../../config/gateway-video-ims.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !profile.ToDispatcherConfig().OrderedGestures {
		t.Fatal("IMS keyword profile did not enable ordered delivery")
	}
	services := profile.ToVideoServices()
	if len(services) != 2 || services["change_background"].AITask != "video_segment" ||
		services["video_effects"].AITask != "gesture_recognition" || !services["video_effects"].SingleLeg {
		t.Fatal("keyword mapping changed the one-service/one-task catalog", services)
	}
	if profile.ToCoordinatorConfig().CallbackRetryBackoff == 0 {
		t.Fatal("configured callback retry backoff was not propagated")
	}
}

// callback.gesture_keywords.same_topic_window_ms (docs/giai-phap-keyword-cung-topic.md): mặc định code 0 = tắt,
// profile IMS 3000; nhận 0..60000, ngoài khoảng thì Load báo lỗi (gateway không khởi động).
func TestGestureKeywordSameTopicWindowConfig(t *testing.T) {
	if Default().Callback.GestureKeywords.SameTopicWindowMs != 0 || result.DefaultGestureKeywordConfig().SameTopicWindowMs != 0 {
		t.Fatal("mặc định trong code phải là 0 (tắt)")
	}
	profile, err := Load("../../config/gateway-video-ims.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := profile.ToCoordinatorConfig().GestureKeywords.WithDefaults().SameTopicWindowMs; got != 3000 {
		t.Fatalf("profile IMS same_topic_window_ms = %d, muốn 3000", got)
	}
	for _, v := range []int64{0, 2500, 60000} {
		cfg, err := Load(writeTemp(t, fmt.Sprintf("callback:\n  gesture_keywords:\n    mode: keyword\n    same_topic_window_ms: %d\n", v)))
		if err != nil {
			t.Fatalf("same_topic_window_ms %d: %v", v, err)
		}
		if got := cfg.ToCoordinatorConfig().GestureKeywords.WithDefaults().SameTopicWindowMs; got != v {
			t.Fatalf("same_topic_window_ms %d không tới sink: %d", v, got)
		}
	}
	for _, invalid := range []string{"-1", "60001"} {
		if _, err := Load(writeTemp(t, "callback:\n  gesture_keywords:\n    same_topic_window_ms: "+invalid+"\n")); err == nil {
			t.Errorf("chấp nhận same_topic_window_ms: %s", invalid)
		}
	}
}
