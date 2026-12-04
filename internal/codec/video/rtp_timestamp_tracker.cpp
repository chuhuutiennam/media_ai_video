#include "rtp_timestamp_tracker.h"

static constexpr uint64_t kRtpClockHz = 90000;
static constexpr uint32_t kHalfRange  = 0x80000000u;
static constexpr int64_t  kWrap       = int64_t{1} << 32;

uint64_t RtpTimestampTracker::Extend(uint32_t rtp_ts) {
    if (!initialized_) {
        initialized_   = true;
        highest_extended_ = rtp_ts;
        base_extended_ = static_cast<uint64_t>(rtp_ts);
        base_set_      = true;
        return static_cast<uint64_t>(rtp_ts);
    }

    // Decode order is not presentation order: a B-frame can belong to the
    // preceding wrap even after a P-frame advanced into the next one. Unwrap
    // to the closest timestamp using a signed modular delta. As with RTP
    // sequence comparisons, samples must be less than half a cycle apart.
    const uint32_t wrapped_delta = rtp_ts - static_cast<uint32_t>(highest_extended_);
    const int64_t delta = wrapped_delta < kHalfRange
        ? static_cast<int64_t>(wrapped_delta)
        : static_cast<int64_t>(wrapped_delta) - kWrap;
    if (delta < 0) {
        const uint64_t backward = static_cast<uint64_t>(-delta);
        // A sample before the unsigned origin cannot be represented in the
        // preceding cycle. Preserve its wire value without advancing the clock
        // (> highest_extended_: ToMilliseconds trả 0 cho giá trị này).
        if (backward > highest_extended_) return static_cast<uint64_t>(rtp_ts);
        return highest_extended_ - backward;
    }
    highest_extended_ += static_cast<uint64_t>(delta);
    return highest_extended_;
}

int64_t RtpTimestampTracker::ToMilliseconds(uint64_t extended_ts) const {
    // Frame ra theo thứ tự hiển thị có thể mang ts nhỏ hơn AU đầu tiên (khi đó base) → 0,
    // không để phép trừ unsigned quay vòng thành số rất lớn. Mẫu lùi quá gốc (Extend giữ giá trị wire, lúc
    // đó > highest_extended_; giá trị Extend trả cho mẫu khác không vượt highest_extended_) cũng nằm trước
    // AU đầu → 0, không thành ~13 h. Phép so dùng highest_extended_ lúc frame ra: frame chờ reorder mà trong
    // lúc đó RTP tiến gần 2^32 tick (hai bước ~2^31) thì không nhận ra — chỉ ở luồng có B-frame với timestamp
    // rác (docs/giai-phap-video-rtp-mf-compat.md §6).
    if (!base_set_ || extended_ts < base_extended_ || extended_ts > highest_extended_) return 0;
    uint64_t delta = extended_ts - base_extended_;
    return static_cast<int64_t>(delta * 1000 / kRtpClockHz);
}

void RtpTimestampTracker::Reset() {
    initialized_   = false;
    highest_extended_ = 0;
    base_extended_ = 0;
    base_set_      = false;
}
