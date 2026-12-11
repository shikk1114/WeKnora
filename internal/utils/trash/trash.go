// Package trash 把文件移入系统回收站/废纸篓，供"删除本地目录源文件"使用。
// 只做"可恢复的移动"，不做永久删除：找不到回收站实现时返回错误，调用方据此
// 提示用户改用"仅从知识库移除"。
package trash

import "errors"

// ErrUnsupported 表示当前平台没有可用的回收站实现。
var ErrUnsupported = errors.New("recycle bin is not supported on this platform")
