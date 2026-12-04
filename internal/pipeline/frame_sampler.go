package pipeline

import "time"

// DefaultSampleBurst: video.sample_burst mặc định (config, coordinator và pipeline dùng chung).
const DefaultSampleBurst = 2

// sampleTolerance: timestamp_ms nguyên ms nên một chu kỳ 15 fps có thể chỉ 66 ms (< 66.67 ms).
const sampleTolerance = time.Millisecond

// frameSampler lấy mẫu frame theo tốc độ trung bình fps (token bucket). Credit cộng theo khoảng timestamp_ms
// từ frame lấy gần nhất, trần burst chu kỳ; đủ một chu kỳ (trừ sai số 1 ms) thì lấy frame và trừ một chu kỳ.
// Nguồn gửi dồn (MF: cặp frame cách 1 ms rồi nghỉ) không mất frame khi tốc độ trung bình không vượt fps;
// nguồn nhanh hơn vẫn ra ≤ fps. Frame đầu luôn lấy, credit khởi đầu một chu kỳ nên không có frame dồn lúc
// đầu. AI đòi timestamp_ms tăng chặt nên frame có timestamp không lớn hơn frame lấy trước không được lấy
// (tắt arrival_timestamp mà RTP lặp/lùi: chờ tới khi vượt mốc đó). Chỉ take() đổi trạng thái: frame không
// lấy (due false, hay JPEG lỗi nên không take) không để lại credit hay mốc, nên một khoảng thời gian không
// được tính hai lần. Không thread-safe: dùng dưới sp.mu.
type frameSampler struct {
	period, capacity time.Duration
	credit           time.Duration // credit sau frame lấy gần nhất
	lastTakenMs      int64         // timestamp frame lấy gần nhất
	taken            bool
	pending          bool // due() vừa trả true: take() ghi pendingCredit/pendingMs
	pendingCredit    time.Duration
	pendingMs        int64
}

// newFrameSampler: fps > 0; burst ≤ 0 dùng DefaultSampleBurst.
func newFrameSampler(fps float64, burst int) frameSampler {
	if burst <= 0 {
		burst = DefaultSampleBurst
	}
	period := time.Duration(float64(time.Second) / fps)
	return frameSampler{period: period, capacity: time.Duration(burst) * period}
}

// due trả true nếu lấy được frame có timestamp_ms ts. Gọi cho mọi frame của nhánh; lấy frame thì gọi take
// ngay sau đó (JPEG lỗi thì không gọi). Không đổi credit hay mốc, chỉ ghi frame chờ take.
func (s *frameSampler) due(ts int64) bool {
	s.pending = false
	credit := s.period
	if s.taken {
		if ts <= s.lastTakenMs {
			return false
		}
		credit = min(s.capacity, s.credit+time.Duration(ts-s.lastTakenMs)*time.Millisecond)
	}
	if credit < s.period-sampleTolerance {
		return false
	}
	s.pending, s.pendingCredit, s.pendingMs = true, credit, ts
	return true
}

// take ghi nhận đã lấy frame vừa qua due; không có tác dụng nếu due vừa rồi trả false hoặc đã take.
func (s *frameSampler) take() {
	if !s.pending {
		return
	}
	s.pending, s.taken = false, true
	s.credit, s.lastTakenMs = s.pendingCredit-s.period, s.pendingMs
}
