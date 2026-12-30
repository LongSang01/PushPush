package pull

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"pushpush/internal/store"
)

// PublishFunc 由 app 层注入，内部走 s.publish(apiKeyID=0, groupIDs, ...)，返回 error 表示发送失败。
type PublishFunc func(groupIDs []int64, title, body, clickURL, tag string, priority int, idemKey string) error

const globalConcurrencyCap = 8 // 引擎全局并发安全阀，分组配额由各拉取分组自行配置

type Engine struct {
	st        *store.Store
	client    *ssrfClient
	jsCache   *jsCodeCache
	pub       PublishFunc
	globalSem chan struct{}

	// IdemKeyFunc 可选：自定义非强制推送的幂等键（例如独立拉取器跨重试复用同一状态迁移键）。
	// 为 nil 时沿用默认按调度时刻生成的幂等键；不影响 pushMode="force" 的测试推送。
	IdemKeyFunc func(task *store.PullTask, newVersion string, defaultKey string) string
	// TokenDecoder 可选：在模板渲染/请求前还原本地存储的加密鉴权凭据（默认原样使用）。
	TokenDecoder func(token string) (string, error)

	mu       sync.Mutex
	limiters map[int64]*groupLimiter
	running  map[int64]bool
}

type RunPreview struct {
	OK         bool              `json:"ok"`
	Result     string            `json:"result"` // first_run / new_version / unchanged / not_modified / rate_limited / throttled / error / test_push
	HTTPStatus int               `json:"http_status"`
	DurationMS int64             `json:"duration_ms"`
	Version    string            `json:"version"`
	Fields     map[string]string `json:"fields,omitempty"`
	Title      string            `json:"title,omitempty"`
	Body       string            `json:"body,omitempty"`
	ClickURL   string            `json:"click_url,omitempty"`
	Tag        string            `json:"tag,omitempty"`
	Priority   int               `json:"priority"`
	WouldPush  bool              `json:"would_push"`
	Pushed     bool              `json:"pushed"`
	Message    string            `json:"message"`
}

func NewEngine(st *store.Store, blockedNets []*net.IPNet, pub PublishFunc) *Engine {
	return &Engine{
		st:        st,
		client:    newSSRFClient(blockedNets),
		jsCache:   newJSCodeCache(),
		pub:       pub,
		globalSem: make(chan struct{}, globalConcurrencyCap),
		limiters:  make(map[int64]*groupLimiter),
		running:   make(map[int64]bool),
	}
}

func (e *Engine) SeedBuiltins() error {
	builtins := []struct {
		slug string
		yml  string
	}{
		{"github_releases", BuiltinGitHubYAML},
		{"gitlab_releases", BuiltinGitLabYAML},
	}
	for _, b := range builtins {
		t, err := ParseTemplate(b.yml)
		if err != nil {
			return fmt.Errorf("内置模板 %s 无效: %w", b.slug, err)
		}
		if err := e.st.UpsertBuiltinPullSource(b.slug, t.Name, strings.TrimSpace(b.yml)); err != nil {
			return err
		}
		if _, err := e.EnsureTemplateGroup(t); err != nil {
			return err
		}
	}
	// 同时确保一个通用默认分组存在，方便自定义模板选择
	_, err := e.st.EnsurePullRateGroup("通用默认", 30, 0, 3)
	return err
}

func (e *Engine) EnsureTemplateGroup(t *Template) (*store.PullRateGroup, error) {
	conc := t.RateGroup.Concurrency
	if conc <= 0 {
		conc = 2
	}
	return e.st.EnsurePullRateGroup(t.RateGroup.Name, t.RateGroup.PerMinute, t.RateGroup.PerHour, conc)
}

func (e *Engine) IsRunning(taskID int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running[taskID]
}

func (e *Engine) tryLockTask(taskID int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if taskID != 0 && e.running[taskID] {
		return false
	}
	if taskID != 0 {
		e.running[taskID] = true
	}
	return true
}

func (e *Engine) unlockTask(taskID int64) {
	if taskID == 0 {
		return
	}
	e.mu.Lock()
	delete(e.running, taskID)
	e.mu.Unlock()
}

func (e *Engine) getLimiter(g *store.PullRateGroup) *groupLimiter {
	e.mu.Lock()
	defer e.mu.Unlock()
	gl, ok := e.limiters[g.ID]
	if !ok {
		past, err := e.st.RecentGroupRequestTimes(g.ID, time.Now().UnixMilli()-3600_000)
		if err != nil {
			past = nil
		}
		gl = newGroupLimiter(g.ID, g.CooldownUntil, g.PerMinute, past, time.Now())
		e.limiters[g.ID] = gl
	}
	return gl
}

func (e *Engine) lookupTemplateGroup(t *Template) *store.PullRateGroup {
	name := strings.TrimSpace(t.RateGroup.Name)
	if name == "" {
		name = "默认拉取分组"
	}
	groups, err := e.st.ListPullRateGroups()
	if err != nil {
		return nil
	}
	for _, g := range groups {
		if g.Name == name {
			return g
		}
	}
	return nil
}

// ClearGroupCooldown 立即清除内存中的分组冷却状态（数据库已由调用方清除）。
func (e *Engine) ClearGroupCooldown(groupID int64) {
	e.mu.Lock()
	gl := e.limiters[groupID]
	e.mu.Unlock()
	if gl != nil {
		gl.mu.Lock()
		gl.cooldownMS = 0
		gl.mu.Unlock()
	}
}

// GroupUsage 返回分组最近一小时已发出请求数和冷却截止时间，供后台列表展示。
func (e *Engine) GroupUsage(g *store.PullRateGroup) (usedHour int, cooldownUntil int64) {
	e.mu.Lock()
	gl := e.limiters[g.ID]
	e.mu.Unlock()
	if gl == nil {
		return 0, g.CooldownUntil
	}
	gl.mu.Lock()
	cutoff := time.Now().UnixMilli() - 3600_000
	n := 0
	for _, ts := range gl.reqTimes {
		if ts > cutoff {
			n++
		}
	}
	memCD := gl.cooldownMS
	gl.mu.Unlock()
	return n, max(memCD, g.CooldownUntil)
}

// Run 启动调度主循环（阻塞直到 ctx 取消）。
func (e *Engine) Run(ctx context.Context) {
	e.reconcileStartup()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.tick(ctx)
		}
	}
}

// reconcileStartup 处理服务停机期间错过的任务：默认不立即补跑一堆，顺延到下一个调度时刻（最小间隔内错过的会正常补）。
func (e *Engine) reconcileStartup() {
	tasks, err := e.st.ListPullTasks()
	if err != nil {
		log.Printf("[pull] 启动读取任务失败: %v", err)
		return
	}
	nowMs := time.Now().UnixMilli()
	for _, t := range tasks {
		if !t.Enabled {
			continue
		}
		if t.NextRunAt <= 0 || t.NextRunAt < nowMs-5*time.Minute.Milliseconds() {
			next, err := NextRunMillis(t.Cron, t.Timezone)
			if err != nil {
				log.Printf("[pull] 任务 #%d cron 无效: %v", t.ID, err)
				continue
			}
			if err := e.st.SetPullTaskNextRun(t.ID, next); err != nil {
				log.Printf("[pull] 顺延任务 #%d 下次运行时间失败: %v", t.ID, err)
			}
		}
	}
}

func (e *Engine) tick(ctx context.Context) {
	nowMs := time.Now().UnixMilli()
	due, err := e.st.DuePullTasks(nowMs, 20)
	if err != nil {
		log.Printf("[pull] 查询到期任务失败: %v", err)
		return
	}
	for _, t := range due {
		if ctx.Err() != nil {
			return
		}
		t := t
		go func() {
			res, err := e.RunSavedTask(ctx, t.ID, false)
			if err != nil {
				log.Printf("[pull] 任务 #%d 运行异常: %v", t.ID, err)
			} else if res.Result == "new_version" || res.Result == "error" {
				log.Printf("[pull] 任务 #%d %s: %s", t.ID, res.Result, res.Message)
			}
		}()
	}
}

type execInput struct {
	task          *store.PullTask
	yamlText      string
	params        map[string]string // nil 表示用 task.ParamsJSON
	authToken     string            // 鉴权 Token 覆盖值
	tokenOverride bool              // 为 true 时即使 authToken 为空也覆盖 task.AuthToken
	useCustom     bool              // 是否使用传入的 yamlText（否则按 task.SourceID 读取）
	persist       bool              // 写入任务状态与 pull_runs
	manual        bool              // 手动运行不推进 next_run_at（限流顺延除外）
	pushMode      string            // "normal" | "never" | "force"
	skipETag      bool              // 测试/预览不带条件请求头，确保拿到完整 body 展示
}

func parseParamsMap(raw string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) == nil {
		for k, v := range m {
			if v == nil {
				out[k] = ""
			} else {
				out[k] = fmt.Sprint(v)
			}
		}
	}
	return out
}

func paramsMapToJSON(m map[string]any) (string, map[string]string, error) {
	strMap := map[string]string{}
	for k, v := range m {
		k = strings.TrimSpace(k)
		if k == "" {
			return "", nil, errors.New("参数名不能为空")
		}
		if v == nil {
			strMap[k] = ""
		} else if s, ok := v.(string); ok {
			strMap[k] = s
		} else {
			strMap[k] = fmt.Sprint(v)
		}
	}
	b, err := json.Marshal(strMap)
	return string(b), strMap, err
}

func (e *Engine) loadSourceYAML(task *store.PullTask, yamlText string, useCustom bool) (string, error) {
	if useCustom {
		return yamlText, nil
	}
	src, err := e.st.GetPullSource(task.SourceID)
	if err != nil {
		return "", errors.New("该任务引用的源模板不存在")
	}
	return src.YAML, nil
}

func (e *Engine) nextAfter(t *store.PullTask, after time.Time) int64 {
	sched, err := cron.ParseStandard(strings.Join(strings.Fields(t.Cron), " "))
	if err != nil {
		return after.Add(24 * time.Hour).UnixMilli()
	}
	loc, err := time.LoadLocation(t.Timezone)
	if err != nil {
		loc = time.Local
	}
	return sched.Next(after.In(loc)).UnixMilli()
}

// RunSavedTask 运行数据库中的任务：scheduled=false 为「立即运行」（正常按版本规则判断推送）。
func (e *Engine) RunSavedTask(ctx context.Context, taskID int64, manual bool) (*RunPreview, error) {
	if !e.tryLockTask(taskID) {
		return nil, errors.New("该任务正在运行中，请稍候")
	}
	defer e.unlockTask(taskID)

	task, err := e.st.GetPullTask(taskID)
	if err != nil {
		return nil, errors.New("订阅任务不存在")
	}
	yml, err := e.loadSourceYAML(task, "", false)
	if err != nil {
		return nil, err
	}
	return e.execute(ctx, execInput{
		task:     task,
		yamlText: yml,
		persist:  true,
		manual:   manual,
		pushMode: "normal",
	}), nil
}

// TestSavedTask 测试任务当前（可含弹窗未保存修改）的配置：默认只预览不推送，push=true 时强制发送一条测试推送。
func (e *Engine) TestSavedTask(ctx context.Context, base *store.PullTask, params map[string]string, tokenOverride *string, push bool) *RunPreview {
	yml, err := e.loadSourceYAML(base, "", false)
	if err != nil {
		return errPreview(err.Error())
	}
	token := base.AuthToken
	if tokenOverride != nil {
		token = *tokenOverride
	}
	mode := "never"
	if push {
		mode = "force"
	}
	return e.execute(ctx, execInput{
		task:          base,
		yamlText:      yml,
		params:        params,
		authToken:     token,
		tokenOverride: tokenOverride != nil,
		persist:       false,
		manual:        true,
		pushMode:      mode,
		skipETag:      true,
	})
}

// PreviewTemplate 直接预览一段 YAML 草稿（可在源模板编辑器里未保存时试运行），永不推送、不改库。
func (e *Engine) PreviewTemplate(ctx context.Context, yamlText string, params map[string]string, authToken string, groupID int64, baselineVersion string) *RunPreview {
	tmp := &store.PullTask{
		ID:          0,
		RateGroupID: groupID,
		LastVersion: baselineVersion,
	}
	return e.execute(ctx, execInput{
		task:      tmp,
		yamlText:  yamlText,
		params:    params,
		authToken: authToken,
		persist:   false,
		manual:    true,
		pushMode:  "never",
		skipETag:  true,
	})
}

func errPreview(msg string) *RunPreview {
	return &RunPreview{OK: false, Result: "error", Message: msg}
}

func (e *Engine) execute(ctx context.Context, in execInput) *RunPreview {
	started := time.Now()
	task := in.task
	preview := &RunPreview{Fields: map[string]string{}, Priority: 3}
	token := task.AuthToken
	if in.tokenOverride || in.authToken != "" {
		token = in.authToken
	}
	finish := func(res *RunPreview) *RunPreview {
		res.DurationMS = time.Since(started).Milliseconds()
		if res.Message != "" {
			res.Message = sanitizeErr(errors.New(res.Message), token, in.authToken).Error()
		}
		return res
	}
	if token != "" && e.TokenDecoder != nil {
		decoded, err := e.TokenDecoder(token)
		if err != nil {
			return finish(errPreview("凭据解密失败: " + err.Error()))
		}
		token = decoded
	}

	t, err := ParseTemplate(in.yamlText)
	if err != nil {
		return finish(errPreview(err.Error()))
	}
	var group *store.PullRateGroup
	ephemeralGroup := false
	if task.RateGroupID <= 0 {
		if in.persist {
			g, err := e.EnsureTemplateGroup(t)
			if err != nil {
				return finish(errPreview(err.Error()))
			}
			group = g
			task.RateGroupID = g.ID
		} else {
			group = e.lookupTemplateGroup(t)
			if group == nil {
				name := strings.TrimSpace(t.RateGroup.Name)
				if name == "" {
					name = "默认拉取分组"
				}
				pm := t.RateGroup.PerMinute
				if pm <= 0 {
					pm = 30
				}
				conc := t.RateGroup.Concurrency
				if conc <= 0 {
					conc = 2
				}
				group = &store.PullRateGroup{
					Name:        name,
					PerMinute:   min(pm, 10000),
					PerHour:     min(t.RateGroup.PerHour, 1000000),
					Concurrency: min(conc, 16),
				}
				ephemeralGroup = true
			}
		}
	} else {
		group, err = e.st.GetPullRateGroup(task.RateGroupID)
		if err != nil {
			return finish(errPreview("拉取限流分组不存在"))
		}
	}
	var gl *groupLimiter
	if ephemeralGroup || !in.persist {
		gl = newGroupLimiter(group.ID, group.CooldownUntil, group.PerMinute, nil, started)
	} else {
		gl = e.getLimiter(group)
		gl.updateCooldown(group.CooldownUntil)
	}

	params := in.params
	if params == nil {
		params = parseParamsMap(task.ParamsJSON)
	}

	// 1. 并发槽（非阻塞，满了稍后重试）与请求预算检查
	if !gl.acquireSlot(group.Concurrency) {
		preview.Result = "throttled"
		preview.Message = fmt.Sprintf("分组「%s」并发已满，稍后重试", group.Name)
		return finish(preview)
	}
	defer gl.releaseSlot()

	allowed, retryAt, reason := gl.checkAndConsume(group, started)
	if !allowed {
		preview.Result = "throttled"
		preview.Message = fmt.Sprintf("%s（分组「%s」），预计 %s 可执行", reason, group.Name, retryAt.Format("15:04:05"))
		if in.persist {
			task.LastStatus = "throttled"
			task.LastError = preview.Message
			task.LastRunAt = started.UnixMilli()
			if !in.manual {
				task.NextRunAt = retryAt.UnixMilli()
			}
			_ = e.st.UpdatePullTaskRunState(task)
			e.st.AddPullRun(&store.PullRun{
				TaskID: task.ID, RateGroupID: group.ID, StartedAt: started.UnixMilli(),
				DurationMS: time.Since(started).Milliseconds(), HTTPStatus: 0,
				Result: "throttled", Message: preview.Message,
			})
		}
		return finish(preview)
	}

	// 2. 全局并发安全阀
	select {
	case e.globalSem <- struct{}{}:
		defer func() { <-e.globalSem }()
	case <-ctx.Done():
		return finish(errPreview("请求已取消"))
	}

	var res *fetchResult
	if t.Type == "script" {
		res, err = e.runScript(ctx, t, params, token)
	} else {
		etag, lastMod := task.LastETag, task.LastModified
		if in.skipETag || in.pushMode == "force" {
			etag, lastMod = "", ""
		}
		res, err = e.client.fetch(ctx, t, params, token, etag, lastMod)
	}
	if err != nil {
		msg := sanitizeErr(err, token).Error()
		preview.Result = "error"
		preview.Message = msg
		e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
		return finish(preview)
	}
	preview.HTTPStatus = res.Status

	// 3. 304 条件请求：远端未变，直接返回（GitHub 304 不占 API 配额）
	if res.Status == 304 {
		preview.OK = true
		preview.Result = "not_modified"
		preview.Version = task.LastVersion
		preview.Message = "304 Not Modified：远端内容未变化，本次未重新解析（不占 API 配额）"
		e.persistOutcome(in.persist, in.manual, task, group.ID, preview, res.Headers.Get("ETag"), res.Headers.Get("Last-Modified"), task.LastVersion, started)
		return finish(preview)
	}

	// 4. YAML 限流检测（优先于普通 match，支持 200/403/429 等任意状态与响应头/JSON 特征）
	if cd, hit, reason := evaluateRateLimit(t, res.Status, res.Headers, res.Body, time.Now()); hit {
		untilMs := time.Now().Add(cd).UnixMilli()
		if in.persist && group.ID > 0 {
			_ = e.st.SetPullGroupCooldown(group.ID, untilMs)
			gl.updateCooldown(untilMs)
		}
		preview.Result = "rate_limited"
		preview.Message = fmt.Sprintf("%s，分组「%s」进入冷却约 %s（至 %s）", reason, group.Name, formatDur(cd), time.UnixMilli(untilMs).Format("15:04:05"))
		e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
		return finish(preview)
	}

	// 5. match 校验与字段提取
	if err := matchSpec(t, res.Status, res.Body); err != nil {
		preview.Result = "error"
		preview.Message = err.Error() + bodyHint(res.Body, token)
		e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
		return finish(preview)
	}
	extractTemplate := t
	for _, spec := range t.Extract {
		if spec.Regex != "" && strings.Contains(spec.Regex, "{{") {
			extractTemplate = &Template{}
			*extractTemplate = *t
			renderedExtract := make(map[string]ExtractSpec, len(t.Extract))
			for k, s := range t.Extract {
				if s.Regex != "" && strings.Contains(s.Regex, "{{") {
					rendered, err := t.renderTemplate(s.Regex, params, token, nil)
					if err != nil {
						preview.Result = "error"
						preview.Message = "渲染 extract." + k + ".regex 失败：" + err.Error()
						e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
						return finish(preview)
					}
					s.Regex = rendered
				}
				renderedExtract[k] = s
			}
			extractTemplate.Extract = renderedExtract
			break
		}
	}
	extracted, err := applyExtract(extractTemplate, res.Body, res.Headers)
	if err != nil {
		preview.Result = "error"
		preview.Message = err.Error()
		e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
		return finish(preview)
	}
	preview.Fields = extracted
	newVersion := strings.TrimSpace(extracted["version"])
	if newVersion == "" {
		preview.Result = "error"
		preview.Message = "未提取到非空的 version（请检查 extract.version 的 json 路径或正则）"
		e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
		return finish(preview)
	}
	preview.Version = newVersion

	title, err1 := t.renderTemplate(t.Output.Title, params, token, extracted)
	body, err2 := t.renderTemplate(t.Output.Body, params, token, extracted)
	clickURL, err3 := t.renderTemplate(t.Output.ClickURL, params, token, extracted)
	tag, err4 := t.renderTemplate(t.Output.Tag, params, token, extracted)
	for _, rerr := range []error{err1, err2, err3, err4} {
		if rerr != nil {
			preview.Result = "error"
			preview.Message = rerr.Error()
			e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
			return finish(preview)
		}
	}
	preview.Title = truncateUTF8(strings.TrimSpace(title), 250)
	preview.Body = truncateUTF8(strings.TrimSpace(body), 8000)
	preview.ClickURL = sanitizeClickURL(clickURL)
	preview.Tag = sanitizeTag(tag)
	preview.Priority = t.Output.Priority
	if preview.Title == "" && preview.Body == "" {
		preview.Title = "仓库有新版本 " + newVersion
	}

	isFirst := task.LastVersion == ""
	changed := false
	switch {
	case isFirst:
		changed = true
	case t.Compare.Mode == "semver":
		changed = semverGreater(newVersion, task.LastVersion)
	default:
		changed = newVersion != task.LastVersion
	}
	normalWouldPush := (!isFirst && changed) || (isFirst && task.NotifyOnFirstRun)
	preview.WouldPush = normalWouldPush

	shouldPush := false
	switch in.pushMode {
	case "force":
		shouldPush = true
	case "never":
		shouldPush = false
	default: // normal
		shouldPush = normalWouldPush
	}

	switch {
	case in.pushMode == "never":
		preview.Result = "preview"
		preview.OK = true
		preview.Message = "试运行成功（未推送）。若现在正式运行，将按规则" + map[bool]string{true: "推送", false: "不推送"}[normalWouldPush]
		if isFirst && !task.NotifyOnFirstRun {
			preview.Message = "试运行成功（未推送）。首次正式运行只记录当前版本、不推送"
		}
		// 预览不写任何任务状态与运行历史
		return finish(preview)

	case !shouldPush:
		if isFirst && !task.NotifyOnFirstRun {
			preview.Result = "first_run"
			preview.Message = "已记录当前版本 " + newVersion + "，本次未推送"
		} else {
			preview.Result = "unchanged"
			preview.Message = "当前版本仍为 " + task.LastVersion + "，无需推送"
		}
		preview.OK = true
		preview.Pushed = false
		versionForState := task.LastVersion
		if preview.Result == "first_run" {
			versionForState = newVersion
		}
		e.persistOutcome(in.persist, in.manual, task, group.ID, preview, res.Headers.Get("ETag"), res.Headers.Get("Last-Modified"), versionForState, started)
		return finish(preview)

	default:
		idemKey := ""
		if in.pushMode == "force" {
			idemKey = fmt.Sprintf("pull-test:%d:%d", task.ID, time.Now().UnixNano())
		} else if in.manual {
			idemKey = fmt.Sprintf("pull:%d:m%d:%s", task.ID, started.UnixMilli()/1000, shortHash(newVersion))
		} else {
			idemKey = fmt.Sprintf("pull:%d:%d:%s", task.ID, task.NextRunAt, shortHash(newVersion))
		}
		if in.pushMode != "force" && e.IdemKeyFunc != nil {
			if custom := strings.TrimSpace(e.IdemKeyFunc(task, newVersion, idemKey)); custom != "" {
				idemKey = custom
			}
		}
		groupIDs := parseGroupIDsJSON(task.GroupIDsJSON)
		if len(groupIDs) == 0 {
			preview.Result = "error"
			preview.Message = "该订阅未配置目标推送分组，无法发送通知"
			e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
			return finish(preview)
		}
		if err := e.pub(groupIDs, preview.Title, preview.Body, preview.ClickURL, preview.Tag, preview.Priority, idemKey); err != nil {
			preview.Result = "error"
			preview.Message = "版本检测到新值但推送失败: " + err.Error()
			e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
			return finish(preview)
		}
		preview.OK = true
		preview.Pushed = true
		if in.pushMode == "force" {
			preview.Result = "test_push"
			preview.Message = "测试推送已发送（未改变正式版本基线）"
			e.persistOutcome(in.persist, in.manual, task, group.ID, preview, task.LastETag, task.LastModified, task.LastVersion, started)
		} else {
			preview.Result = "new_version"
			preview.Message = fmt.Sprintf("检测到新版本 %s，已推送", newVersion)
			// 推送成功后才更新 last_version
			e.persistOutcome(in.persist, in.manual, task, group.ID, preview, res.Headers.Get("ETag"), res.Headers.Get("Last-Modified"), newVersion, started)
		}
		return finish(preview)
	}
}

func (e *Engine) persistOutcome(persist, manual bool, task *store.PullTask, groupID int64, preview *RunPreview, etag, lastMod, versionForState string, started time.Time) {
	preview.DurationMS = time.Since(started).Milliseconds()
	if preview.Message != "" {
		preview.Message = sanitizeErr(errors.New(preview.Message), task.AuthToken).Error()
	}
	if !persist {
		return
	}
	task.LastStatus = preview.Result
	task.LastError = ""
	if preview.Result == "error" || preview.Result == "rate_limited" || preview.Result == "throttled" {
		task.LastError = truncateUTF8(preview.Message, 1000)
	}
	if versionForState != "" {
		task.LastVersion = versionForState
	}
	// 304 时响应头未带 ETag 则保留旧值继续可用
	if etag != "" || preview.HTTPStatus != 304 {
		task.LastETag = etag
	}
	if lastMod != "" || preview.HTTPStatus != 304 {
		task.LastModified = lastMod
	}
	task.LastRunAt = started.UnixMilli()
	if !manual {
		if preview.Result == "rate_limited" {
			// 分组冷却结束后尽快补跑一次（取冷却截止时间）
			if g, err := e.st.GetPullRateGroup(groupID); err == nil && g.CooldownUntil > time.Now().UnixMilli() {
				task.NextRunAt = g.CooldownUntil
			} else {
				task.NextRunAt = e.nextAfter(task, time.Now())
			}
		} else {
			task.NextRunAt = e.nextAfter(task, time.Now())
		}
	}
	_ = e.st.UpdatePullTaskRunState(task)

	msg := truncateUTF8(preview.Message, 500)
	e.st.AddPullRun(&store.PullRun{
		TaskID:      task.ID,
		RateGroupID: groupID,
		StartedAt:   started.UnixMilli(),
		DurationMS:  preview.DurationMS,
		HTTPStatus:  preview.HTTPStatus,
		Result:      preview.Result,
		Version:     preview.Version,
		Pushed:      preview.Pushed,
		Message:     msg,
	})
}

func bodyHint(body []byte, token string) string {
	s := strings.TrimSpace(string(body))
	if s == "" {
		return ""
	}
	s = sanitizeErr(errors.New(s), token).Error()
	s = strings.Join(strings.Fields(s), " ")
	s = truncateUTF8(s, 200)
	return "；响应摘要: " + s
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func formatDur(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	if m < 1 {
		return fmt.Sprintf("%d 秒", int(d.Round(time.Second)/time.Second))
	}
	return fmt.Sprintf("%d 分钟", m)
}

func parseGroupIDsJSON(raw string) []int64 {
	var ids []int64
	_ = json.Unmarshal([]byte(raw), &ids)
	return ids
}

// ParamsFromAny 将前端传来的任意标量 JSON 对象参数转换为 string map 与存储用 JSON。
func ParamsFromAny(m map[string]any) (string, map[string]string, error) {
	return paramsMapToJSON(m)
}
