// Package dash 提供纯 Go 静态 VOD MPEG-DASH（.mpd）协议引擎实现。
// 支持 SegmentTemplate（含 SegmentTimeline）、SegmentList 与 SegmentBase 三种分段寻址模式，
// 支持多 Period、多轨道选择与多文件落盘，并对 DRM（ContentProtection）与动态直播（type="dynamic"）
// 执行 fail-closed 明确拒绝。
package dash
