package app

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"pushpush/internal/security"
)

// RunCLI 是 push-server 命令行入口（含 reset-admin 子命令）。
func RunCLI() {
	// 紧急重置管理员子命令：push-server reset-admin -config /etc/push/config.yml
	if len(os.Args) > 1 && os.Args[1] == "reset-admin" {
		runResetAdmin(os.Args[2:])
		return
	}

	fs := flag.NewFlagSet("push-server", flag.ExitOnError)
	cfgPath := fs.String("config", "", "配置文件路径 (YAML)，不指定则使用内置默认值")
	_ = fs.Parse(os.Args[1:])

	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("[启动失败] 配置无效: %v", err)
	}
	st, err := OpenStore(cfg.DataDir)
	if err != nil {
		log.Fatalf("[启动失败] 数据库初始化失败: %v", err)
	}
	defer st.Close()

	srv, err := NewServer(cfg, st)
	if err != nil {
		log.Fatalf("[启动失败] 服务初始化失败: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// 若尚未初始化管理员，生成或恢复一次性初始化码
	if srv.needsSetup() {
		code, err := srv.InitSetupCodeIfNeeded()
		if err != nil {
			log.Fatalf("[启动失败] 生成初始化码失败: %v", err)
		}
		log.Printf("==================================================================")
		log.Printf("[初始化] 尚未创建管理员账号，请访问管理页面完成初始化：")
		if cfg.IsTLS() {
			log.Printf("[初始化] https://<服务器地址>%s/admin/", cfg.BasePath)
		} else {
			log.Printf("[初始化] https://<你的域名>%s/admin/ （本地直连可用 http://%s%s/admin/）", cfg.BasePath, cfg.Listen, cfg.BasePath)
		}
		log.Printf("[初始化] 一次性初始化码: %s", code)
		log.Printf("[初始化] 也可查看文件: %s", filepath.Join(cfg.DataDir, "initial_setup_code"))
		log.Printf("==================================================================")
	}

	srv.RunBackground(ctx)

	httpSrv := srv.buildHTTPServer()
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Fatalf("[启动失败] 无法监听 %s: %v", cfg.Listen, err)
	}
	logStartupInfo(httpSrv)
	modeStr := "Nginx 反代 (HTTP)"
	if cfg.IsTLS() {
		modeStr = "独立 SSL (HTTPS/WSS)，证书支持热加载"
	}
	log.Printf("[启动] 运行模式: %s，数据目录: %s", modeStr, cfg.DataDir)

	// SIGHUP 平滑重载：重新加载 SSL 证书与数据库设置，不断开现有 WSS 连接
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hupCh:
				if srv.certReloader != nil {
					if err := srv.certReloader.Reload(); err != nil {
						log.Printf("[重载] 证书重载失败（继续沿用旧证书）: %v", err)
					} else {
						log.Printf("[重载] SSL 证书重载成功")
					}
				}
				stCfg := st.LoadSettings()
				if err := srv.updateSettings(stCfg); err == nil {
					log.Printf("[重载] 业务设置已从数据库重新加载")
				}
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.listenAndServe(httpSrv, ln)
	}()

	select {
	case <-ctx.Done():
		log.Printf("[停机] 收到停机信号，开始优雅关闭...")
	case err := <-errCh:
		if err != nil {
			log.Fatalf("[运行错误] HTTP 服务异常退出: %v", err)
		}
		return
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.hub.CloseAll()
	_ = httpSrv.Shutdown(shutdownCtx)
	srv.flushKeyTouches()
	log.Printf("[停机] 服务已安全退出")
}

func runResetAdmin(args []string) {
	fs := flag.NewFlagSet("reset-admin", flag.ExitOnError)
	cfgPath := fs.String("config", "", "配置文件路径")
	_ = fs.Parse(args)
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("配置无效: %v", err)
	}
	st, err := OpenStore(cfg.DataDir)
	if err != nil {
		log.Fatalf("数据库打开失败: %v", err)
	}
	defer st.Close()

	var id int64
	err = st.DB.QueryRow(`SELECT id FROM admin_users ORDER BY id LIMIT 1`).Scan(&id)
	if err != nil {
		log.Fatalf("尚未初始化管理员，请先启动服务并通过网页初始化向导创建")
	}
	newPw := "Rst-" + security.RandomHex(10) // 20+ 字符强随机新密码
	ph, err := security.HashPassword(newPw)
	if err != nil {
		log.Fatalf("密码哈希失败: %v", err)
	}
	st.WriteMu.Lock()
	_, err = st.DB.Exec(`UPDATE admin_users SET password_hash=?, totp_secret='' WHERE id=?`, ph, id)
	st.WriteMu.Unlock()
	if err != nil {
		log.Fatalf("重置失败: %v", err)
	}
	st.Audit("admin_password_reset_cli", "localhost", "通过 CLI reset-admin 重置管理员密码")
	fmt.Printf("\n管理员密码已重置（同时已关闭 TOTP 两步验证）。\n")
	fmt.Printf("新密码（请立即登录后在设置页修改）: %s\n\n", newPw)
	fmt.Printf("为使内存中的旧会话立即失效，请重启服务：systemctl restart pushpush\n")
}
