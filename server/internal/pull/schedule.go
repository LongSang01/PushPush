package pull

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

const MinScheduleInterval = 5 * time.Minute

// ValidateSchedule 校验标准 5 段 cron（分 时 日 月 周）与 IANA 时区，并限制最小间隔不小于 5 分钟。
func ValidateSchedule(cronExpr string, timezone string) (cron.Schedule, *time.Location, time.Time, error) {
	now := time.Now()
	cronExpr = strings.Join(strings.Fields(cronExpr), " ")
	sched, err := cron.ParseStandard(cronExpr)
	if err != nil {
		return nil, nil, now, fmt.Errorf("cron 表达式无效（需为标准 5 段：分 时 日 月 周，如 0 9 * * *）: %w", err)
	}
	if timezone == "" {
		timezone = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, nil, now, fmt.Errorf("无效时区 %q（示例 Asia/Shanghai）", timezone)
	}
	base := now.In(loc)
	// 在未来 48 次触发中检查最小间隔
	prev := sched.Next(base)
	minGap := 365 * 24 * time.Hour
	for i := 0; i < 48; i++ {
		next := sched.Next(prev)
		if gap := next.Sub(prev); gap < minGap {
			minGap = gap
		}
		prev = next
	}
	if minGap < MinScheduleInterval {
		return nil, nil, now, errors.New("拉取间隔不能小于 5 分钟（防止触发外部 API 限流），建议使用每天固定时间或 */30 等间隔")
	}
	return sched, loc, now, nil
}

func NextRunMillis(cronExpr, timezone string) (int64, error) {
	sched, loc, now, err := ValidateSchedule(cronExpr, timezone)
	if err != nil {
		return 0, err
	}
	return sched.Next(now.In(loc)).UnixMilli(), nil
}

func NextRunAfterMillis(sched cron.Schedule, loc *time.Location, after time.Time) int64 {
	return sched.Next(after.In(loc)).UnixMilli()
}
