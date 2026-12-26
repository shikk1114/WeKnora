package logger

import (
	"bytes"
	"errors"
	"testing"
)

type brokenWriter struct {
	calls int
}

func (b *brokenWriter) Write(p []byte) (int, error) {
	b.calls++
	return 0, errors.New("The handle is invalid.")
}

// 第一路失败时第二路仍须收到完整内容：这正是 GUI 进程里 os.Stdout 失效、
// 文件日志被 io.MultiWriter 一并丢弃的回归点。
func TestLogFanoutKeepsWritingAfterFailure(t *testing.T) {
	bad := &brokenWriter{}
	var file bytes.Buffer

	n, err := logFanout{bad, &file}.Write([]byte("hello\n"))
	if err != nil {
		t.Fatalf("fanout 不应把单路错误上抛，得到 %v", err)
	}
	if n != len("hello\n") {
		t.Fatalf("Write 返回 %d，期望 %d", n, len("hello\n"))
	}
	if got := file.String(); got != "hello\n" {
		t.Fatalf("文件路收到 %q，期望 \"hello\\n\"", got)
	}
	if bad.calls != 1 {
		t.Fatalf("失败路应被调用一次，实际 %d", bad.calls)
	}
}

func TestLogFanoutToleratesAllWritersFailing(t *testing.T) {
	w := logFanout{&brokenWriter{}, &brokenWriter{}}
	n, err := w.Write([]byte("x"))
	if err != nil {
		t.Fatalf("全部失败时也不应报错，得到 %v", err)
	}
	if n != 1 {
		t.Fatalf("应声称写入 1 字节，得到 %d", n)
	}
}

func TestLogFanoutEmpty(t *testing.T) {
	n, err := logFanout{}.Write([]byte("abc"))
	if err != nil || n != 3 {
		t.Fatalf("空 fanout 应正常返回 (3,nil)，得到 (%d,%v)", n, err)
	}
}
