package security

import (
	"testing"
	"time"
)

func TestSecurityHelpers(t *testing.T) {
	// 密码哈希与校验
	h, err := HashPassword("my-very-secret-password")
	if err != nil || !VerifyPassword(h, "my-very-secret-password") || VerifyPassword(h, "wrong") {
		t.Fatal("Argon2id 密码哈希校验异常")
	}
	// TOTP 自校验
	sec := GenerateTOTPSecret()
	code, err := TOTPAt(sec, time.Now())
	if err != nil || !VerifyTOTP(sec, code) || VerifyTOTP(sec, "000000") {
		t.Fatal("TOTP 生成/校验异常")
	}
}

func TestArgonSemaphoreBlocking(t *testing.T) {
	defer func() {
		for len(argonSem) > 0 {
			<-argonSem
		}
	}()
	dummyHash, err := HashPassword("dummy-password-for-constant-time")
	if err != nil {
		t.Fatal(err)
	}
	// VerifyPassword 必须经全局信号量执行：占满 3 个槽位后阻塞，释放 1 个后完成
	for i := 0; i < 3; i++ {
		argonSem <- struct{}{}
	}
	done := make(chan bool, 1)
	go func() { done <- VerifyPassword(dummyHash, "wrong-password") }()
	select {
	case <-done:
		t.Fatal("槽位占满时 VerifyPassword 不应并发执行")
	case <-time.After(50 * time.Millisecond):
	}
	<-argonSem
	select {
	case ok := <-done:
		if ok {
			t.Fatal("错误密码不应校验通过")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("释放槽位后 VerifyPassword 未完成")
	}
	<-argonSem
	<-argonSem

	// 尝试非阻塞接口在满槽时立即失败
	for i := 0; i < 3; i++ {
		argonSem <- struct{}{}
	}
	if _, acquired := TryVerifyPassword(dummyHash, "x"); acquired {
		t.Fatal("满槽时 TryVerifyPassword 不应获取成功")
	}
	for i := 0; i < 3; i++ {
		<-argonSem
	}
}

func TestTOTPSHA1RFC6238Vectors(t *testing.T) {
	// RFC 6238 Appendix B：ASCII "12345678901234567890" 的 Base32
	const sec = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	c1, err := TOTPAt(sec, time.Unix(59, 0))
	if err != nil || c1 != "287082" {
		t.Fatalf("T=59s 期望 6 位 SHA1 码 287082，实际 %s err=%v", c1, err)
	}
	c2, err := TOTPAt(sec, time.Unix(1111111109, 0))
	if err != nil || c2 != "081804" {
		t.Fatalf("T=1111111109 期望 081804，实际 %s err=%v", c2, err)
	}
	step, ok := VerifyTOTPStep(sec, "287082", time.Unix(59, 0))
	if !ok || step != 1 {
		t.Fatalf("VerifyTOTPStep 应返回 step=1，实际 %d %v", step, ok)
	}
}
