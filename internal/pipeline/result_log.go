package pipeline

import "go.uber.org/zap"

// VideoResultLogFields tóm tắt kết quả AI video cho log: định danh frame và vài số liệu, không có mảng RLE
// hay toạ độ tay. Dùng chung cho log nhận từ AI (internal/ai) và log bản tin HTTP/2 gửi MF
// (internal/result, http_body: compact) để hai dòng có cùng tên trường. Không phải video: không có trường nào.
func VideoResultLogFields(r RecognitionResult) []zap.Field {
	if g := r.GestureResult; r.IsVideoGesture() && g != nil {
		labels, reactions := make([]string, 0, len(g.Hands)), []string{}
		for _, h := range g.Hands {
			labels = append(labels, h.RawLabel)
			if h.ActiveReaction != nil {
				reactions = append(reactions, h.ActiveReaction.Gesture)
			}
		}
		return []zap.Field{zap.Int64("frame_id", g.FrameID), zap.String("response_id", g.ResponseID),
			zap.Uint32("rtp_timestamp", g.RTPTimestamp), zap.Int64("timestamp_ms", g.TimestampMs), zap.String("status", g.Status),
			zap.Int("hands", len(g.Hands)), zap.Strings("labels", labels), zap.Strings("reactions", reactions)}
	}
	m := r.VideoMask
	if m == nil {
		return nil
	}
	f := []zap.Field{zap.Int64("frame_id", m.FrameID), zap.Uint32("rtp_timestamp", m.RTPTimestamp), zap.String("status", m.Status),
		zap.Int32("mask_w", m.MaskWidth), zap.Int32("mask_h", m.MaskHeight), zap.Int("rle_runs", len(m.RLECounts)),
		zap.Float32("ai_latency_ms", m.LatencyMs)}
	if m.ErrorMessage != "" {
		f = append(f, zap.String("error", m.ErrorMessage))
	}
	return f
}

// VideoResultFrameID trả về frame_id của kết quả mask/gesture; 0 nếu không phải kết quả video.
func VideoResultFrameID(r RecognitionResult) int64 {
	if g := r.GestureResult; r.IsVideoGesture() && g != nil {
		return g.FrameID
	}
	if r.VideoMask != nil {
		return r.VideoMask.FrameID
	}
	return 0
}
