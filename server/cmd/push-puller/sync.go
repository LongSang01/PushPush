package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"pushpush/internal/pull"
	"pushpush/internal/store"
)

const sourceSlugPrefix = "puller_src_"

// syncToStore 把外部配置声明式同步到本地私有 SQLite，返回任务名 -> 本地任务 ID。
// 已有任务通过 UpdatePullTask 更新配置，保留 last_version / ETag 等运行基线；
// 从配置中移除的任务会从本地库删除（避免 engine.Run 继续调度幽灵任务）。
func syncToStore(cfg *Config, st *store.Store, engine *pull.Engine) (map[string]int64, error) {
	existingTasks, err := st.ListPullTasks()
	if err != nil {
		return nil, err
	}
	existingSources, err := st.ListPullSources()
	if err != nil {
		return nil, err
	}
	srcBySlug := map[string]*store.PullSource{}
	for _, s := range existingSources {
		srcBySlug[s.Slug] = s
	}
	tasksByName := map[string]*store.PullTask{}
	for _, t := range existingTasks {
		if _, ok := tasksByName[t.Name]; !ok {
			tasksByName[t.Name] = t
		}
	}

	nowMs := time.Now().UnixMilli()
	outIDs := map[string]int64{}
	usedTaskIDs := map[int64]bool{}
	usedSourceIDs := map[int64]bool{}

	for i := range cfg.Tasks {
		tc := &cfg.Tasks[i]
		tmpl, err := pull.ParseTemplate(tc.resolvedYAML)
		if err != nil {
			return nil, err
		}
		group, err := engine.EnsureTemplateGroup(tmpl)
		if err != nil {
			return nil, fmt.Errorf("任务 %q 初始化限流分组失败: %w", tc.Name, err)
		}

		sum := sha256.Sum256([]byte(tc.Name))
		slug := sourceSlugPrefix + hex.EncodeToString(sum[:8])
		srcName := strings.TrimSpace(tmpl.Name)
		if srcName == "" {
			srcName = tc.Name
		}
		src := srcBySlug[slug]
		if src == nil {
			src = &store.PullSource{Slug: slug, Name: srcName, YAML: tc.resolvedYAML}
			if err := st.CreatePullSource(src); err != nil {
				return nil, err
			}
		} else if src.YAML != tc.resolvedYAML || src.Name != srcName {
			src.Name = srcName
			src.YAML = tc.resolvedYAML
			if err := st.UpdatePullSource(src); err != nil {
				return nil, err
			}
		}
		usedSourceIDs[src.ID] = true

		paramsJSON, _, err := pull.ParamsFromAny(paramsAnyFromStrings(tc.resolvedParam))
		if err != nil {
			return nil, err
		}
		enabled := tc.isEnabled()
		storedToken, err := encryptStoredToken(tc.resolvedToken, cfg.SecretKey)
		if err != nil {
			return nil, err
		}

		if old := tasksByName[tc.Name]; old != nil {
			nextRun := old.NextRunAt
			if nextRun <= nowMs || old.Cron != tc.Cron || old.Timezone != tc.Timezone {
				nextRun, err = pull.NextRunMillis(tc.Cron, tc.Timezone)
				if err != nil {
					return nil, err
				}
			}
			old.SourceID = src.ID
			old.ParamsJSON = paramsJSON
			old.AuthToken = storedToken
			old.Cron = tc.Cron
			old.Timezone = tc.Timezone
			old.RateGroupID = group.ID
			old.GroupIDsJSON = "[1]" // 占位：远端目标分组由 API Key 绑定决定
			old.NotifyOnFirstRun = tc.NotifyOnFirstRun
			old.Enabled = enabled
			old.NextRunAt = nextRun
			if err := st.UpdatePullTask(old); err != nil {
				return nil, err
			}
			outIDs[tc.Name] = old.ID
			usedTaskIDs[old.ID] = true
		} else {
			nextRun, err := pull.NextRunMillis(tc.Cron, tc.Timezone)
			if err != nil {
				return nil, err
			}
			t := &store.PullTask{
				SourceID:         src.ID,
				Name:             tc.Name,
				ParamsJSON:       paramsJSON,
				AuthToken:        storedToken,
				Cron:             tc.Cron,
				Timezone:         tc.Timezone,
				RateGroupID:      group.ID,
				GroupIDsJSON:     "[1]",
				NotifyOnFirstRun: tc.NotifyOnFirstRun,
				Enabled:          enabled,
				NextRunAt:        nextRun,
			}
			if err := st.CreatePullTask(t); err != nil {
				return nil, err
			}
			outIDs[tc.Name] = t.ID
			usedTaskIDs[t.ID] = true
		}
	}

	// 清理配置中已移除的旧任务（仅限本拉取器管理的本地库）
	for _, old := range existingTasks {
		if !usedTaskIDs[old.ID] {
			if err := st.DeletePullTask(old.ID); err != nil {
				return nil, fmt.Errorf("清理已移除的本地任务 %q 失败: %w", old.Name, err)
			}
		}
	}
	// 清理不再被引用的 puller 源模板
	remainingTasks, err := st.ListPullTasks()
	if err != nil {
		return nil, err
	}
	remainingSrcIDs := map[int64]bool{}
	for _, t := range remainingTasks {
		remainingSrcIDs[t.SourceID] = true
	}
	for _, s := range existingSources {
		if strings.HasPrefix(s.Slug, sourceSlugPrefix) && !remainingSrcIDs[s.ID] {
			_ = st.DeletePullSource(s.ID)
		}
	}
	return outIDs, nil
}

func paramsAnyFromStrings(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
