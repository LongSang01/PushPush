package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"pushpush/internal/pull"
	"pushpush/internal/store"
)

var version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("push-puller", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "puller.yml", "配置文件路径")
	once := fs.Bool("once", false, "对所有启用任务立即执行一轮后退出（结果写入 stdout JSON 数组）")
	runName := fs.String("run", "", "立即运行指定名称的任务一次（即使 enabled=false，按正常版本/推送规则执行并持久化）")
	testName := fs.String("test", "", "测试指定名称的任务一次（默认只预览不推送；配合 -push 强制发送一条测试推送但不改基线）")
	testPush := fs.Bool("push", false, "配合 -test 使用：等同服务端「测试推送」，即使版本未变也发送一条测试消息，不修改正式版本基线")
	checkOnly := fs.Bool("check", false, "只校验配置、模板与密钥可读性后退出，不联网也不打开状态库")
	encryptMode := fs.Bool("encrypt", false, "从标准输入读取明文密码/Token，输出 AES 加密后的 enc:v1: 密文后退出")
	encryptKey := fs.String("encrypt-key", "", "配合 -encrypt 使用自定义密钥（默认 PushPush@2026）")
	showVersion := fs.Bool("version", false, "输出版本号后退出")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *encryptMode {
		plain, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取标准输入失败: %v\n", err)
			return 1
		}
		s := strings.TrimRight(string(plain), "\r\n")
		if s == "" {
			fmt.Fprintln(os.Stderr, "标准输入为空，无法加密")
			return 1
		}
		key := *encryptKey
		if key == "" {
			key = DefaultSecretKey
		}
		ciphertext, err := encryptSecret(s, key)
		if err != nil {
			fmt.Fprintf(os.Stderr, "加密失败: %v\n", err)
			return 1
		}
		fmt.Println(ciphertext)
		return 0
	}
	if *showVersion {
		fmt.Println("push-puller", version)
		return 0
	}

	modeCount := 0
	for _, on := range []bool{*once, *checkOnly, *runName != "", *testName != ""} {
		if on {
			modeCount++
		}
	}
	if *testPush && *testName == "" {
		fmt.Fprintln(os.Stderr, "-push 需与 -test 任务名 搭配使用")
		return 2
	}
	if modeCount > 1 {
		fmt.Fprintln(os.Stderr, "-once、-check、-run、-test 互斥，请只选择一种模式")
		return 2
	}

	cfg, err := LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置错误: %v\n", err)
		return 1
	}
	if *checkOnly {
		fmt.Printf("配置与模板校验通过：共 %d 个任务，远端 %s\n", len(cfg.Tasks), cfg.Remote.URL)
		for i := range cfg.Tasks {
			t := &cfg.Tasks[i]
			next, _ := pull.NextRunMillis(t.Cron, t.Timezone)
			fmt.Printf("  - %s: enabled=%v cron=%q (%s) next=%s 参数=%v 凭据=%v\n",
				t.Name, t.isEnabled(), t.Cron, t.Timezone, time.UnixMilli(next).Format(time.RFC3339),
				paramKeys(t.resolvedParam), t.resolvedToken != "")
		}
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.OpenStore(cfg.DataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开本地状态库失败: %v\n", err)
		return 1
	}
	defer st.Close()

	pub, err := newRemotePublisher(cfg.Remote, cfg.remoteAPIKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化远端推送器失败: %v\n", err)
		return 1
	}
	engine := pull.NewEngine(st, cfg.BlockedNets(), pub.publish(ctx))
	engine.IdemKeyFunc = pub.idemKeyFunc
	engine.TokenDecoder = tokenDecoderFor(cfg.SecretKey)

	taskIDs, err := syncToStore(cfg, st, engine)
	if err != nil {
		fmt.Fprintf(os.Stderr, "同步任务到本地状态库失败: %v\n", err)
		return 1
	}

	switch {
	case *testName != "":
		id, ok := taskIDs[*testName]
		if !ok {
			fmt.Fprintf(os.Stderr, "未找到名为 %q 的任务\n", *testName)
			return 2
		}
		task, err := st.GetPullTask(id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取任务失败: %v\n", err)
			return 1
		}
		res := engine.TestSavedTask(ctx, task, nil, nil, *testPush)
		printJSON(res)
		if res.OK {
			return 0
		}
		return 1

	case *runName != "":
		id, ok := taskIDs[*runName]
		if !ok {
			fmt.Fprintf(os.Stderr, "未找到名为 %q 的任务\n", *runName)
			return 2
		}
		res, err := engine.RunSavedTask(ctx, id, true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "运行失败: %v\n", err)
			return 1
		}
		printJSON(res)
		if res.OK {
			return 0
		}
		return 1

	case *once:
		results := make([]*pull.RunPreview, 0, len(cfg.Tasks))
		allOK := true
		for i := range cfg.Tasks {
			if ctx.Err() != nil {
				allOK = false
				break
			}
			t := &cfg.Tasks[i]
			if !t.isEnabled() {
				continue
			}
			runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			res, err := engine.RunSavedTask(runCtx, taskIDs[t.Name], false)
			cancel()
			if err != nil {
				res = &pull.RunPreview{OK: false, Result: "error", Message: err.Error()}
			}
			results = append(results, res)
			if !res.OK {
				allOK = false
			}
		}
		printJSON(results)
		if allOK {
			return 0
		}
		return 1

	default:
		log.Printf("[push-puller] 启动：远端 %s，本地状态目录 %s，共 %d 个任务", pub.endpoint, cfg.DataDir, len(cfg.Tasks))
		for i := range cfg.Tasks {
			t := &cfg.Tasks[i]
			task, err := st.GetPullTask(taskIDs[t.Name])
			if err != nil {
				continue
			}
			log.Printf("[push-puller] 任务 %q enabled=%v cron=%q 下次运行 %s", t.Name, t.isEnabled(), t.Cron,
				time.UnixMilli(task.NextRunAt).Format("2006-01-02 15:04:05"))
		}
		engine.Run(ctx)
		log.Printf("[push-puller] 收到退出信号，已停止调度")
		return 0
	}
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func paramKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
