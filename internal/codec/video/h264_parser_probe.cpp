// Chỉ test dùng (h264_parser_probe.go): chạy riêng H264RtpParser, trả loại và kích thước từng NAL của mỗi access
// unit — decoder chỉ đưa access unit vào libavcodec, không trả ra. Không nằm trong API C (video_decoder.h).
#include "h264_rtp_parser.h"

#include <cstddef>
#include <cstdint>

// video_h264_parser_probe đẩy n gói (payload i = data[offs[i], offs[i+1]), sequence seqs[i]) qua parser, ghi
// cặp (loại NAL, số byte NAL) của từng access unit ra out, mỗi access unit kết thúc bằng -1. Trả số phần tử cần
// ghi (lớn hơn cap thì out bị cắt).
extern "C" int video_h264_parser_probe(int merge_param_sets, const uint8_t* data, const size_t* offs,
                                       const uint32_t* ts, const uint8_t* markers, const uint16_t* seqs, int n,
                                       int* out, int cap) {
    H264RtpParser parser(2 * 1024 * 1024, 8 * 1024 * 1024, true, merge_param_sets != 0);
    int written = 0;
    auto put = [&](int v) {
        if (written < cap) out[written] = v;
        written++;
    };
    H264AccessUnit au;
    for (int i = 0; i < n; i++) {
        parser.Push(seqs[i], ts[i], markers[i] != 0, data + offs[i], offs[i + 1] - offs[i]);
        while (parser.PopAccessUnit(au)) {
            // Parser ghi start code 4 byte 00 00 00 01 trước mỗi NAL (NAL hợp lệ không chứa chuỗi này).
            const size_t size  = au.data.size();
            size_t       start = 0; // vị trí byte đầu của NAL đang đọc, 0 = chưa có
            for (size_t j = 0; j + 4 <= size; j++) {
                if (au.data[j] == 0 && au.data[j + 1] == 0 && au.data[j + 2] == 0 && au.data[j + 3] == 1) {
                    if (start) put(static_cast<int>(j - start));
                    if (j + 4 < size) put(au.data[j + 4] & 0x1F);
                    start = j + 4;
                    j += 3;
                }
            }
            if (start) put(static_cast<int>(size - start));
            put(-1);
        }
    }
    return written;
}
