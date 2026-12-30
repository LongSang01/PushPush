<template>
  <div>
    <div class="subtabs mb12">
      <button v-for="t in subTabs" :key="t.key" type="button" class="btn" :class="{ primary: subTab === t.key }" @click="subTab = t.key">
        {{ t.label }}
      </button>
    </div>

    <div v-if="subTab === 'tasks'">
      <div class="alert info mb12">
        <div>
          <strong>说明：</strong>首次运行默认只记下当前版本、不推送，之后发现新版本才会推送通知。定时规则最小间隔 5 分钟。
        </div>
      </div>
      <div class="card">
        <h3>
          <span>订阅任务（{{ taskTotal }}）</span>
          <div class="actions">
            <button class="btn sm" @click="refreshTasksAndGroups">刷新</button>
            <button class="btn sm primary" @click="openCreateTask">新建任务</button>
          </div>
        </h3>
        <div class="table-wrap">
          <table class="task-table">
            <colgroup>
              <col style="width:23%"><col style="width:13%"><col style="width:13%"><col style="width:9%"><col style="width:11%"><col style="width:12%"><col style="width:240px">
            </colgroup>
            <thead>
              <tr>
                <th>名称</th><th>当前版本</th><th>定时</th><th>限流组</th><th>推送分组</th><th>状态</th><th class="col-actions">操作</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="t in tasks" :key="t.id">
                <td>
                  <div class="cell-ellipsis" style="font-weight:600" :title="t.name">{{ t.name }}</div>
                  <div class="mono muted cell-ellipsis" style="font-size:11px" :title="(t.source_name || '') + ' ' + shortParams(t.params)">{{ t.source_name || '—' }}<template v-if="shortParams(t.params)"> · {{ shortParams(t.params) }}</template></div>
                </td>
                <td class="mono cell-ellipsis" :title="t.last_version || ''">{{ t.last_version || '未运行' }}</td>
                <td>
                  <div class="cell-ellipsis" :title="t.cron + '（' + t.timezone + '）'">{{ cronLabel(t.cron) }}</div>
                  <div v-if="t.enabled" class="muted cell-ellipsis" style="font-size:11px">下次 {{ shortNextTime(t.next_run_at) }}</div>
                </td>
                <td class="cell-ellipsis" :title="rateGroupName(t.rate_group_id)">{{ rateGroupName(t.rate_group_id) }}</td>
                <td class="cell-ellipsis" :title="allGroupNamesTitle(t.group_ids)">
                  <span class="badge blue">{{ firstGroupName(t.group_ids) }}</span><span v-if="extraGroupCount(t.group_ids) > 0" class="badge" style="margin-left:3px">+{{ extraGroupCount(t.group_ids) }}</span>
                </td>
                <td class="cell-ellipsis">
                  <span class="badge" :class="taskStatus(t).cls">{{ taskStatus(t).text }}</span><span v-if="t.last_error" style="color:var(--warn);margin-left:4px;cursor:help" :title="t.last_error">!</span>
                </td>
                <td class="col-actions">
                  <div class="actions row-nowrap">
                    <button class="btn sm primary btn-compact" :disabled="!!actionBusy[t.id]" @click="runTask(t)">{{ actionBusy[t.id] === 'run' ? '运行中' : '运行' }}</button>
                    <button class="btn sm btn-compact" @click="openEditTask(t)">编辑</button>
                    <button class="btn sm btn-compact" @click="openHistory(t)">历史</button>
                    <button class="btn sm btn-compact" @click="toggleTask(t)">{{ t.enabled ? '停用' : '启用' }}</button>
                    <button class="btn sm danger btn-compact" @click="removeTask(t)">删除</button>
                  </div>
                </td>
              </tr>
              <tr v-if="!tasks.length"><td colspan="7" class="muted" style="text-align:center;padding:24px">暂无订阅任务</td></tr>
            </tbody>
          </table>
        </div>
        <Pager :total="taskTotal" :page="taskPage" :page-size="20" @change="onTaskPageChange" />
      </div>
    </div>

    <div v-if="subTab === 'groups'">
      <div class="alert info mb12">
        <div>
          <strong>限流分组（拉取预算共享）：</strong>同一分组内的多个订阅共享每分钟令牌桶、每小时滑动窗口和并发上限。
          例如多个 GitHub 仓库放进「GitHub」组统一限制每分钟/每小时请求量。当任一任务响应命中源模板 YAML 的 <span class="mono">rate_limit</span> 规则时，
          整个分组进入冷却，冷却截止时间持久化保存（重启不丢），组内任务自动顺延。
        </div>
      </div>
      <div class="card">
        <h3>
          <span>拉取限流分组（{{ rateGroupTotal }}）</span>
          <div class="actions">
            <button class="btn sm" @click="loadRateGroups">刷新</button>
            <button class="btn sm primary" @click="openCreateGroup">新建拉取分组</button>
          </div>
        </h3>
        <div class="table-wrap">
          <table>
            <thead><tr><th>名称</th><th>每分钟上限</th><th>每小时上限</th><th>并发上限</th><th>组内任务</th><th>冷却状态</th><th>操作</th></tr></thead>
            <tbody>
              <tr v-for="g in rateGroups" :key="g.id">
                <td style="font-weight:600">{{ g.name }} <span class="muted">#{{ g.id }}</span></td>
                <td>{{ g.per_minute > 0 ? g.per_minute + ' 次/分' : '不限' }}</td>
                <td>{{ g.per_hour > 0 ? g.per_hour + ' 次/时' : '不限' }} <span class="muted">（1h 内已用 {{ g.used_hour }}）</span></td>
                <td>{{ g.concurrency }}</td>
                <td>{{ g.task_count }} 个</td>
                <td>
                  <template v-if="g.effective_cooldown_until && g.effective_cooldown_until > nowMs">
                    <span class="badge amber">冷却中至 {{ fmtTime(g.effective_cooldown_until) }}</span>
                    <button class="btn sm" style="margin-left:6px" @click="clearCooldown(g)">清除冷却</button>
                  </template>
                  <span v-else class="badge green">正常</span>
                </td>
                <td>
                  <div class="actions">
                    <button class="btn sm" @click="openEditGroup(g)">编辑配额</button>
                    <button class="btn sm danger" @click="removeGroup(g)">删除</button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <Pager :total="rateGroupTotal" :page="rateGroupPage" :page-size="20" @change="onRateGroupPageChange" />
      </div>
    </div>

    <div v-if="subTab === 'sources'">
      <div class="alert info mb12">
        <div>
          <strong>声明式 YAML 拉取模板：</strong>模板描述「如何发 HTTPS 请求 → 如何判断成功/限流 → 如何提取版本等字段 → 如何渲染推送文案」。
          内置 GitHub / GitLab 模板只读（升级服务端时会同步更新），可点击「另存为副本」修改后供自己或内网服务使用。自定义模板默认仅允许 https:// 公网地址。
        </div>
      </div>

      <div class="card">
        <h3>
          <span>源模板（{{ sourceTotal }}）</span>
          <div class="actions">
            <button class="btn sm" @click="openDocs">YAML 模板文档</button>
            <button class="btn sm primary" @click="openNewSource">新建自定义模板</button>
          </div>
        </h3>
        <div class="table-wrap">
          <table>
            <thead><tr><th>名称</th><th>Slug</th><th>类型</th><th>参数提示</th><th>默认拉取分组</th><th>更新时间</th><th style="min-width:270px">操作</th></tr></thead>
            <tbody>
              <tr v-for="s in sources" :key="s.id">
                <td style="font-weight:600">{{ s.name }}</td>
                <td class="mono">{{ s.slug }}</td>
                <td><span class="badge" :class="s.is_builtin ? 'blue' : 'green'">{{ s.is_builtin ? '内置只读' : '自定义' }}</span></td>
                <td class="mono" style="font-size:12px">{{ (s.params_hint || []).join(', ') || '—' }}</td>
                <td class="muted" style="font-size:12px">{{ groupNameInYaml(s.yaml) }}</td>
                <td class="muted" style="font-size:12px;white-space:nowrap">{{ fmtTime(s.updated_at) }}</td>
                <td style="white-space:nowrap;min-width:270px">
                  <div class="actions row-nowrap">
                    <button class="btn sm" @click="openSourceEditor(s, false)">{{ s.is_builtin ? '查看 / 试运行' : '编辑' }}</button>
                    <button class="btn sm" @click="openSourceEditor(s, true)">另存为副本</button>
                    <button v-if="!s.is_builtin" class="btn sm danger" @click="removeSource(s)">删除</button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <Pager :total="sourceTotal" :page="sourcePage" :page-size="20" @change="onSourcePageChange" />
      </div>
    </div>

    <div v-if="taskModal" class="modal-mask" @click.self="taskModal = null">
      <div class="modal" style="max-width:860px">
        <h3>{{ taskModal.id ? '编辑订阅任务 #' + taskModal.id : '新建订阅任务' }}</h3>
        <form @submit.prevent="saveTask">
          <div class="grid cols-2">
            <label class="field">
              <span>源模板</span>
              <select v-model.number="taskForm.source_id" :disabled="!!taskModal.id" @change="onTaskSourceChange">
                <option v-for="s in allSources" :key="s.id" :value="s.id">{{ s.name }}{{ s.is_builtin ? '（内置）' : '' }}</option>
                <option v-if="taskModal.id && !allSources.some(s => s.id === taskForm.source_id)" :value="taskForm.source_id">模板 #{{ taskForm.source_id }}</option>
              </select>
            </label>
            <label class="field"><span>任务名称</span><input v-model.trim="taskForm.name" required maxlength="64" placeholder="如：cli/cli 新版本提醒" /></label>
          </div>

          <div class="field mb12">
            <div class="muted" style="font-size:13px;margin-bottom:6px">模板参数（对应 YAML 中的 params.xxx；标「可选」的留空将使用模板默认值）</div>
            <div class="grid cols-3">
              <label v-for="p in selectedSourceHints" :key="p" class="field" style="margin-bottom:6px">
                <span class="mono">{{ p }}</span>
                <input v-model="taskForm.paramValues[p]" :placeholder="paramPlaceholder(p)" />
              </label>
            </div>
            <div v-if="!selectedSourceHints.length" class="muted" style="font-size:12px">该模板无需额外参数</div>
          </div>

          <div class="grid cols-2">
            <label class="field">
              <span>Token / Password / Secret</span>
              <input v-model="taskForm.auth_token" type="password" autocomplete="new-password" :placeholder="taskModal.has_token ? '已保存，留空保持不变' : '填入 Token、密码或 Secret（无需鉴权可留空）'" />
            </label>
            <label v-if="taskModal.has_token" class="field">
              <span>凭据操作</span>
              <label style="display:flex;align-items:center;gap:8px;height:38px;font-weight:400"><input type="checkbox" v-model="taskForm.clear_token" style="width:auto" /> 清除已保存的 Token / Password</label>
            </label>
          </div>

          <div class="grid cols-3">
            <label class="field">
              <span>cron 表达式（分 时 日 月 周）</span>
              <input v-model.trim="taskForm.cron" required class="mono" placeholder="0 9 * * *" />
            </label>
            <label class="field">
              <span>快捷周期</span>
              <select v-model="cronPreset" @change="applyCronPreset">
                <option value="">自定义（保留左侧输入）</option>
                <option value="0 9 * * *">每天 09:00</option>
                <option value="0 12 * * *">每天 12:00</option>
                <option value="0 20 * * *">每天 20:00</option>
                <option value="0 */6 * * *">每 6 小时</option>
                <option value="*/30 * * * *">每 30 分钟</option>
                <option value="0 * * * *">每小时整点</option>
              </select>
            </label>
            <label class="field">
              <span>时区</span>
              <select v-model="taskForm.timezone">
                <option value="Asia/Shanghai">Asia/Shanghai（北京时间）</option>
                <option value="UTC">UTC</option>
                <option value="Asia/Tokyo">Asia/Tokyo</option>
                <option value="Europe/London">Europe/London</option>
                <option value="America/New_York">America/New_York</option>
                <option value="America/Los_Angeles">America/Los_Angeles</option>
              </select>
            </label>
          </div>

          <div class="grid cols-2">
            <label class="field">
              <span>拉取限流分组（共享请求预算与限流冷却）</span>
              <select v-model.number="taskForm.rate_group_id">
                <option :value="0">自动使用模板默认分组</option>
                <option v-for="g in allRateGroups" :key="g.id" :value="g.id">{{ g.name }}（{{ g.per_minute || '∞' }}/分 · {{ g.per_hour || '∞' }}/时）</option>
              </select>
            </label>
            <label class="field">
              <span>运行选项</span>
              <div style="display:flex;flex-direction:column;gap:4px;font-weight:400;font-size:13px;padding-top:4px">
                <label><input type="checkbox" v-model="taskForm.enabled" style="width:auto" /> 启用定时调度</label>
                <label><input type="checkbox" v-model="taskForm.notify_on_first_run" style="width:auto" /> 首次运行时推送当前版本</label>
              </div>
            </label>
          </div>

          <div class="field mb12">
            <div class="muted" style="font-size:13px;margin-bottom:6px">目标推送设备分组（必选）</div>
            <GroupMultiSelect v-model="taskForm.group_ids" :groups="deviceGroups" />
          </div>

          <div v-if="testResult" class="result-box mb12" :class="testResult.ok ? 'ok' : 'err'">
            <div style="font-weight:600;margin-bottom:6px">
              {{ testResult.ok ? '✓' : '✕' }} {{ testResult.message }}（HTTP {{ testResult.http_status || '—' }}，{{ testResult.duration_ms }}ms）
            </div>
            <div v-if="testResult.title" style="font-size:13px"><strong>标题预览：</strong>{{ testResult.title }}</div>
            <pre v-if="testResult.body" class="preview-body">{{ testResult.body }}</pre>
            <div v-if="testResult.click_url" class="mono" style="font-size:12px">链接：{{ testResult.click_url }}</div>
          </div>

          <div class="actions" style="justify-content:space-between;flex-wrap:wrap">
            <div class="actions">
              <button type="button" class="btn" :disabled="testBusy" @click="testTask(false)">{{ testBusy ? '请求中…' : '试运行（不推送）' }}</button>
              <button type="button" class="btn" :disabled="testBusy" @click="testTask(true)">发送一条测试推送</button>
            </div>
            <div class="actions">
              <button type="button" class="btn" @click="taskModal = null">取消</button>
              <button type="submit" class="btn primary" :disabled="saveBusy">保存任务</button>
            </div>
          </div>
        </form>
      </div>
    </div>

    <div v-if="groupModal" class="modal-mask" @click.self="groupModal = null">
      <div class="modal" style="max-width:520px">
        <h3>{{ groupModal.id ? '编辑拉取分组 #' + groupModal.id : '新建拉取分组' }}</h3>
        <form @submit.prevent="saveGroup">
          <label class="field"><span>分组名称</span><input v-model.trim="groupForm.name" required maxlength="32" placeholder="如 GitHub、GitLab、内网服务" /></label>
          <div class="grid cols-3">
            <label class="field"><span>每分钟上限（0 不限）</span><input v-model.number="groupForm.per_minute" type="number" step="1" min="0" max="10000" required /></label>
            <label class="field"><span>每小时上限（0 不限）</span><input v-model.number="groupForm.per_hour" type="number" step="1" min="0" max="1000000" required /></label>
            <label class="field"><span>并发请求数</span><input v-model.number="groupForm.concurrency" type="number" step="1" min="1" max="16" required /></label>
          </div>
          <p class="muted" style="font-size:12px">提示：GitHub 未带 Token 匿名 REST API 限额为 60 次/小时/IP；带 Token 后为 5000 次/小时。修改配额不会清除当前冷却（可在列表中单独清除）。</p>
          <div class="actions" style="justify-content:flex-end">
            <button type="button" class="btn" @click="groupModal = null">取消</button>
            <button type="submit" class="btn primary">保存</button>
          </div>
        </form>
      </div>
    </div>

    <div v-if="sourceModal" class="modal-mask" @click.self="sourceModal = null">
      <div class="modal" style="max-width:1000px">
        <h3>{{ sourceModal.title }}</h3>
        <div v-if="sourceModal.readonly" class="alert info mb12">
          内置模板为只读。你可以修改下方参数后点击「试运行」验证，确认后点击「另存为自定义模板」保存为自己的模板（不会被后续服务升级覆盖）。
        </div>
        <label class="field"><span>模板显示名称</span><input v-model.trim="sourceForm.name" :disabled="sourceModal.readonly" maxlength="64" /></label>
        <div class="field" style="margin-bottom:6px">
          <div style="display:flex;align-items:center;justify-content:space-between;flex-wrap:wrap;gap:8px">
            <span style="font-size:13px;color:#64748b">YAML 模板内容（必填项只有 name 和 request.url，其余都有默认值可省略）</span>
            <div class="actions">
              <button type="button" class="btn sm" @click="openDocs">完整 YAML 文档</button>
              <template v-if="!sourceModal.readonly">
                <span class="muted" style="font-size:12px">填入示例：</span>
                <button type="button" class="btn sm" @click="applyExample(examples.get)">极简 GET</button>
                <button type="button" class="btn sm" @click="applyExample(examples.post)">POST JSON（含 body）</button>
                <button type="button" class="btn sm" @click="applyExample(examples.form)">POST 表单</button>
                <button type="button" class="btn sm" @click="applyExample(examples.regex)">正则提取网页</button>
              </template>
            </div>
          </div>
          <textarea v-model="sourceForm.yaml" class="mono yaml-editor" rows="18" spellcheck="false" :readonly="sourceModal.readonly" style="margin-top:6px"></textarea>
        </div>

        <div class="card" style="background:#f8fafc;padding:14px">
          <h4 style="margin:0 0 10px;font-size:14px">草稿试运行（不推送、不修改任何任务版本基线）</h4>
          <div class="grid cols-3">
            <label class="field"><span>测试参数 JSON</span><input v-model="previewForm.paramsJSON" class="mono" placeholder='{"owner":"cli","repo":"cli"}' /></label>
            <label class="field"><span>测试 Token / Password / Secret</span><input v-model="previewForm.auth_token" type="password" autocomplete="off" placeholder="留空沿用任务已保存值，或临时填入密码 / Token" /></label>
            <label class="field">
              <span>拉取限流分组</span>
              <select v-model.number="previewForm.rate_group_id">
                <option :value="0">模板默认分组</option>
                <option v-for="g in allRateGroups" :key="g.id" :value="g.id">{{ g.name }}</option>
              </select>
            </label>
          </div>
          <label class="field"><span>模拟历史版本基线（可选，用于验证 compare 判断逻辑）</span><input v-model.trim="previewForm.baseline_version" class="mono" placeholder="留空则模拟首次运行" /></label>
          <button type="button" class="btn primary sm" :disabled="previewBusy" @click="runPreview">{{ previewBusy ? '试运行中…' : '校验 YAML 并试运行' }}</button>

          <div v-if="previewResult" class="result-box mt12" :class="previewResult.ok ? 'ok' : 'err'">
            <div style="font-weight:600">{{ previewResult.message }}（HTTP {{ previewResult.http_status || '—' }}，{{ previewResult.duration_ms }}ms）</div>
            <div v-if="previewResult.version" class="mt8">提取版本：<strong class="mono">{{ previewResult.version }}</strong> · 若正式运行{{ previewResult.would_push ? '将推送' : '不推送' }}</div>
            <div v-if="previewResult.fields && Object.keys(previewResult.fields).length" style="margin-top:6px;font-size:12px">
              <div v-for="(v, k) in previewResult.fields" :key="k" class="mono" style="word-break:break-all"><strong>{{ k }}</strong>: {{ v }}</div>
            </div>
            <div v-if="previewResult.title" style="margin-top:8px"><strong>标题：</strong>{{ previewResult.title }}</div>
            <pre v-if="previewResult.body" class="preview-body">{{ previewResult.body }}</pre>
            <div v-if="previewResult.click_url" class="mono" style="font-size:12px">链接：{{ previewResult.click_url }}</div>
          </div>
        </div>

        <div class="actions mt16" style="justify-content:flex-end">
          <button type="button" class="btn" @click="sourceModal = null">关闭</button>
          <button type="button" class="btn primary" :disabled="saveBusy" @click="saveSource(sourceModal.mode === 'copy' || sourceModal.readonly || !sourceModal.id)">
            {{ sourceModal.readonly ? '另存为自定义模板' : (sourceModal.mode === 'copy' ? '另存为新模板' : '保存修改') }}
          </button>
        </div>
      </div>
    </div>

    <div v-if="historyModal" class="modal-mask" @click.self="historyModal = null">
      <div class="modal" style="max-width:900px">
        <h3>运行历史 · {{ historyModal.name }}</h3>
        <div class="table-wrap">
          <table>
            <thead><tr><th>时间</th><th>结果</th><th>HTTP</th><th>版本</th><th>推送</th><th>耗时</th><th>详情</th></tr></thead>
            <tbody>
              <tr v-for="r in historyItems" :key="r.id">
                <td class="muted" style="font-size:12px;white-space:nowrap">{{ fmtTime(r.started_at) }}</td>
                <td><span class="badge" :class="statusBadgeClass(r.result)">{{ statusLabel(r.result) }}</span></td>
                <td class="mono">{{ r.http_status || '—' }}</td>
                <td class="mono">{{ r.version || '—' }}</td>
                <td>{{ r.pushed ? '是' : '否' }}</td>
                <td class="muted">{{ r.duration_ms }}ms</td>
                <td style="font-size:12px;max-width:360px;word-break:break-all">{{ r.message }}</td>
              </tr>
              <tr v-if="!historyItems.length"><td colspan="7" class="muted" style="text-align:center;padding:20px">暂无运行记录</td></tr>
            </tbody>
          </table>
        </div>
        <Pager :total="historyTotal" :page="historyPage" :page-size="20" @change="onHistoryPageChange" />
        <div class="actions mt12" style="justify-content:flex-end"><button class="btn" @click="historyModal = null">关闭</button></div>
      </div>
    </div>

    <div v-if="showDocs" class="modal-mask doc-modal-mask" @click.self="showDocs = false">
      <div ref="docModalRef" class="modal doc-modal">
        <div class="doc-head">
          <h3 style="margin:0">源模板文档 · YAML 全量说明</h3>
          <button type="button" class="btn sm" @click="showDocs = false">关闭</button>
        </div>

        <div class="doc-tabs">
          <button v-for="s in docSections" :key="s.id" type="button" class="btn sm" @click="jumpDoc(s.id)">{{ s.label }}</button>
        </div>

        <div class="alert info doc-intro">
          模板是声明式的 YAML，描述「发什么 HTTPS 请求 → 什么响应算成功/限流 → 提取哪些字段 → 渲染什么推送文案」。<strong>最少只需 name 和 request.url 两项</strong>即可运行。所有字段严格校验，拼错字段名、未知模板变量或不支持的过滤器在保存/试运行时就会报错提示。
        </div>

        <section data-doc-sec="examples" class="doc-sec">
          <h4 class="doc-subtitle">1. 完整 YAML 示例（可直接复制或填入编辑器）</h4>
          <div class="doc-tabs">
            <button v-for="e in docExamples" :key="e.key" type="button" class="btn sm" :class="{ primary: docTab === e.key }" @click="docTab = e.key">{{ e.label }}</button>
          </div>
          <div class="doc-code-wrap">
            <div class="doc-code-actions">
              <button v-if="sourceModal && !sourceModal.readonly" type="button" class="btn sm" @click="applyDocExample">填入当前编辑器</button>
              <button type="button" class="btn sm primary" @click="copyText(activeDocExample.yaml)">复制 YAML</button>
            </div>
            <pre class="doc-code">{{ activeDocExample.yaml }}</pre>
          </div>
        </section>

        <section data-doc-sec="request" class="doc-sec">
          <h4 class="doc-subtitle">2. 顶层字段与 request（请求构造）</h4>
          <div class="table-wrap">
            <table class="doc-param-table">
              <thead><tr><th>字段</th><th>类型 / 必填</th><th>默认值</th><th>说明</th></tr></thead>
              <tbody>
                <tr><td class="mono">version</td><td>int · 可选</td><td class="mono">1</td><td>模板格式版本号，当前仅支持 <code>1</code>（或省略 / 写 0）</td></tr>
                <tr><td class="mono">name</td><td>string · <strong>必填</strong></td><td>—</td><td>模板名称，最长 64 个字符；省略 output.title 时也用作默认标题前缀</td></tr>
                <tr><td class="mono">type</td><td>string · 可选</td><td class="mono">http</td><td>拉取类型，当前仅支持 <code>http</code>（一期仅支持 HTTP + JSON/文本解析）</td></tr>
                <tr><td class="mono">request.method</td><td>string · 可选</td><td class="mono">GET</td><td>HTTP 方法，仅支持大写/小写自动转大写的 <code>GET</code>、<code>POST</code>、<code>PUT</code>、<code>HEAD</code>、<code>PATCH</code></td></tr>
                <tr><td class="mono">request.url</td><td>string · <strong>必填</strong></td><td>—</td><td>请求地址，支持 <code v-text="'{{ params.xxx }}'"></code>、<code v-text="'{{ auth_token }}'"></code> 变量与过滤器。禁止 userinfo（user:pass@）；默认仅允许 https://</td></tr>
                <tr><td class="mono">request.headers</td><td>map · 可选</td><td>空</td><td>请求头键值对，值支持模板渲染。<strong>值为空字符串、或 auth_token 留空时的 Bearer 头（Bearer 后无内容）会自动省略不发送</strong>；POST JSON 需自行加 Content-Type: application/json。header 名和值不允许换行符（防 CRLF 注入）</td></tr>
                <tr><td class="mono">request.body</td><td>string 或 map/list · 可选</td><td>空</td><td><strong>仅 POST / PUT / PATCH 发送</strong>（GET/HEAD 自动忽略）。① 直接写 YAML 字典/数组：自动序列化为 JSON 字符串；② 写字符串 / |- 多行块：原样作为请求体（JSON 原文或 a=1&amp;b=2 表单串）。内部支持 params/auth_token 变量</td></tr>
                <tr><td class="mono">request.timeout_seconds</td><td>int · 可选</td><td class="mono">10</td><td>单次请求超时秒数（含读响应体），整数范围 <strong>1~30</strong> 秒</td></tr>
                <tr><td class="mono">request.allow_http</td><td>bool · 可选</td><td class="mono">false</td><td>设为 true 时允许 http:// 明文请求（方便调试普通 HTTP 接口）；<strong>仍受 config.yml 的 IP 黑名单约束</strong></td></tr>
                <tr><td class="mono">request.no_redirect</td><td>bool · 可选</td><td class="mono">false</td><td>设为 true 时不跟随 3xx 跳转，直接返回原响应（默认上限 3 次跳转）；配合 <code>match.status: [302]</code> 和 <code>header: Location</code> 可直接读取重定向地址，用于请求 GitHub releases/latest 不占 API 配额</td></tr>
              </tbody>
            </table>
          </div>
        </section>

        <section data-doc-sec="extract" class="doc-sec">
          <h4 class="doc-subtitle">3. match（响应匹配）与 extract（字段提取）</h4>
          <div class="table-wrap">
            <table class="doc-param-table">
              <thead><tr><th>字段</th><th>类型 / 必填</th><th>默认值</th><th>说明</th></tr></thead>
              <tbody>
                <tr><td class="mono">match.status</td><td>int 数组 · 可选</td><td class="mono">[200]</td><td>允许的 HTTP 状态码列表（100~599），不在列表内按 error 处理并附带响应摘要。304 由框架提前处理，无需写入</td></tr>
                <tr><td class="mono">match.json_equals</td><td>map · 可选</td><td>空</td><td>业务字段精确校验：键为 gjson 路径、值为期望字符串（建议加引号），<strong>所有键值都相等</strong>才通过；要求响应 body 为合法 JSON。例如 <code v-text="'{ code: &quot;0&quot; }'"></code></td></tr>
                <tr><td class="mono">extract</td><td>map · 可选</td><td class="mono">version: { json: tag_name }</td><td>提取字段映射。<strong>extract 里必须有 version 键</strong>（用于版本比较与去重；只有整块 extract 省略时才自动补默认 version）；若自定义了 extract 却漏掉 version 会报错。字段名仅限字母/数字/下划线且以字母或下划线开头</td></tr>
                <tr><td class="mono">extract.&lt;字段&gt;.json</td><td>string · 三选一</td><td>—</td><td>按 <strong>gjson 路径</strong>从 JSON 提取（路径本身不支持模板变量，只写静态路径）。提取结果若是数字自动转字符串，若是对象/数组取其原始 JSON 文本；路径不存在得到空串</td></tr>
                <tr><td class="mono">extract.&lt;字段&gt;.regex</td><td>string · 三选一</td><td>—</td><td>用正则表达式提取（Go RE2 引擎，支持 <code>(?s)</code> 跨行、<code>(?m)</code> 多行）。<strong>正则含捕获组 (...) 时取第 1 个捕获组内容，不含捕获组时取整个匹配</strong>；支持非捕获组 (?:...)。未匹配到则为空串；支持 <code v-text="'{{ params.xxx }}'"></code> 模板参数（可用参数传入不同匹配规则来共用模板）</td></tr>
                <tr><td class="mono">extract.&lt;字段&gt;.from</td><td>string · 可选</td><td>整个 body</td><td>仅配合 regex 使用：指定正则匹配的文本来源。① 写<strong>另一个 extract 字段名</strong>（先做二次提取，自动处理依赖顺序与循环引用检测）；② 写 <strong>gjson 路径</strong>（先从 JSON 取该路径字符串再正则）。省略则直接对原始响应文本匹配</td></tr>
                <tr><td class="mono">extract.&lt;字段&gt;.header</td><td>string · 三选一</td><td>—</td><td>从 HTTP 响应头提取（大小写不敏感），例如 <code>{ header: "X-Version" }</code></td></tr>
                <tr><td class="mono">extract.&lt;字段&gt;.max_bytes</td><td>int · 可选</td><td class="mono">4000</td><td>单字段最大保留字节数，范围 <strong>0~8192</strong>（0 用默认 4000）。超长截断按 UTF-8 字符边界裁剪不乱码，并去除首尾空白</td></tr>
              </tbody>
            </table>
          </div>
          <p class="muted doc-note">三选一规则：每个 extract 字段在 <code>json</code>、<code>regex</code>、<code>header</code> 中必须恰好写一个，写 0 个或多个都会报错。纯 HTML / 纯文本 / YAML 响应只要用 regex（不配 json/json_equals）就不会要求响应是合法 JSON。</p>

          <h4 class="doc-subtitle mt16">gjson 常用路径速查（json 字段用）</h4>
          <div class="table-wrap">
            <table class="doc-param-table">
              <thead><tr><th>gjson 路径</th><th>对应 JSON 示例</th><th>提取结果</th></tr></thead>
              <tbody>
                <tr><td class="mono">tag_name</td><td class="mono">{"tag_name":"v1.2.0"}</td><td class="mono">v1.2.0</td></tr>
                <tr><td class="mono">data.list.0.version</td><td class="mono">{"data":{"list":[{"version":"2.0"}]}}</td><td><code class="mono">2.0</code>（数组下标从 0 开始）</td></tr>
                <tr><td class="mono">items.#(name=="stable").ver</td><td class="mono">{"items":[{"name":"beta","ver":"3"},{"name":"stable","ver":"1"}]}</td><td><code class="mono">1</code>（#(...) 数组条件查询）</td></tr>
                <tr><td class="mono">assets.#(name%*.apk).browser_download_url</td><td class="mono">GitHub assets 数组</td><td>第一个名字以 .apk 结尾的资产直链（% 为模糊匹配）</td></tr>
              </tbody>
            </table>
          </div>
        </section>

        <section data-doc-sec="output" class="doc-sec">
          <h4 class="doc-subtitle">4. compare（版本比较）与 output（推送文案）</h4>
          <div class="table-wrap">
            <table class="doc-param-table">
              <thead><tr><th>字段</th><th>类型 / 必填</th><th>默认值</th><th>说明</th></tr></thead>
              <tbody>
                <tr><td class="mono">compare.mode</td><td>string · 可选</td><td class="mono">change</td><td><code>change</code>：新提取的 version 与上次保存的 last_version 字符串不同就推；<code>semver</code>：仅新版本号大于旧版本才推（支持 v/V 前缀、不足 3 段补 0、-rc.1 预发布比较、忽略 +build 元数据；无法解析为非标 semver 时退化为字符串不等）</td></tr>
                <tr><td class="mono">output.title</td><td>string · 可选</td><td v-text="'模板名 更新 {{ version }}'"></td><td>推送标题模板。trim 后按 UTF-8 安全截断到 <strong>250 字节</strong>；若标题和正文渲染后都为空则兜底为「仓库有新版本 &lt;version&gt;」</td></tr>
                <tr><td class="mono">output.body</td><td>string · 可选</td><td class="mono">""</td><td>推送正文模板。trim 后截断到 <strong>8000 字节</strong>（服务端上限 8192）。<strong>提示：下载链接只放在 click_url 即可，不要再重复写进 body，否则详情页会显示两次链接</strong></td></tr>
                <tr><td class="mono">output.click_url</td><td>string · 可选</td><td class="mono">""</td><td>点击打开链接。<strong>仅保留 https:// 开头且不超过 2000 字节的地址</strong>（http 或其他协议会被置空）。安卓详情页展示这条链接并提供「打开链接」按钮</td></tr>
                <tr><td class="mono">output.priority</td><td>int · 可选</td><td class="mono">3</td><td>优先级整数 1~5：1-2 低优先级静默渠道，3 普通，4 高优先级（震动），5 紧急</td></tr>
                <tr><td class="mono">output.tag</td><td>string · 可选</td><td class="mono">""</td><td>折叠标签：仅保留字母、数字及 <code>-_.:</code>，其他字符替换为 <code>-</code> 并去掉首尾连字符，最长 64 字节。<strong>相同 tag 的新通知会覆盖系统栏里的旧通知</strong>（同仓库更新不会刷屏）</td></tr>
              </tbody>
            </table>
          </div>
        </section>

        <section data-doc-sec="vars" class="doc-sec">
          <h4 class="doc-subtitle" v-text="'5. 模板变量与过滤器（{{ }} 语法）'"></h4>
          <div class="table-wrap">
            <table class="doc-param-table">
              <thead><tr><th>写法</th><th>可用位置</th><th>说明</th></tr></thead>
              <tbody>
                <tr><td class="mono" v-text="'{{ params.xxx }}'"></td><td>全部位置（url/headers/body/output）</td><td>引用任务参数 params.xxx。参数名须符合字母/数字/下划线规则；未提供且无 default 时渲染报错</td></tr>
                <tr><td class="mono" v-text="'{{ auth_token }}'"></td><td>全部位置</td><td>引用该任务的 Token / Password / Secret（任务弹窗对应密码框；脚本模板可读 ctx.auth_token）。任务接口永不回显原文</td></tr>
                <tr><td class="mono" v-text="'{{ version }} 或 {{ notes }}'"></td><td><strong>仅 output 文案</strong></td><td>直接写 extract 里定义的字段名（不要写成 extract.version）。request 的 url/headers/body 里不能用（发请求时还没拿到响应，写了会报未定义变量）</td></tr>
                <tr><td class="mono">| trim</td><td>全部位置</td><td>去除字符串首尾空白字符</td></tr>
                <tr><td class="mono">| urlencode</td><td>全部位置</td><td>URL 编码（PathEscape：路径段安全转义，如 <code>a/b</code> → <code>a%2Fb</code>，中文转 %XX）</td></tr>
                <tr><td class="mono" v-text="'| default(\'stable\')'"></td><td>全部位置</td><td>值为空字符串或 params 参数未提供时，使用括号里的字面量默认值（支持单/双引号）。<strong>注意括号里写的是字面字符串，不能引用另一个变量</strong></td></tr>
              </tbody>
            </table>
          </div>
          <p class="muted doc-note">
            安全与细节：模板采用<strong>单次替换</strong>（例如 release notes 里包含 <code v-text="'{{ ... }}'"></code> 不会被二次当成模板解析）；变量名和过滤器名在 YAML 解析时静态校验，写错名字保存时就报错。<strong>YAML 语法注意：以 <code v-text="'{{ ...'"></code> 开头的值必须用引号包住</strong>（包括 request.body 字典里的值，如 <code class="mono" v-text="'project: &quot;{{ params.project }}&quot;'"></code>），否则 YAML 会把开头的 { 当成行内字典解析失败。
          </p>
        </section>

        <section data-doc-sec="ratelimit" class="doc-sec">
          <h4 class="doc-subtitle">6. rate_group（限流分组）与 rate_limit（YAML 限流检测）</h4>
          <div class="table-wrap">
            <table class="doc-param-table">
              <thead><tr><th>字段</th><th>类型 / 必填</th><th>默认值</th><th>说明</th></tr></thead>
              <tbody>
                <tr><td class="mono">rate_group.name</td><td>string · 可选</td><td class="mono">默认拉取分组</td><td>模板推荐归入的拉取分组名。任务创建/编辑时若手动选了「拉取限流分组」，<strong>以任务上选的分组为准</strong>；选「自动使用模板默认分组」（或值为 0）时才按这里查/建</td></tr>
                <tr><td class="mono">rate_group.per_minute</td><td>int · 可选</td><td class="mono">30</td><td>每分钟令牌桶上限。<strong>仅在按名称首次自动创建该分组时作为初始值</strong>，分组一旦创建，之后修改以「拉取分组」页里的配置为准（改模板不会覆盖线上已调好的配额）</td></tr>
                <tr><td class="mono">rate_group.per_hour</td><td>int · 可选</td><td class="mono">0</td><td>每小时滑动窗口请求上限（首次建组初始值），0 表示不限每小时次数</td></tr>
                <tr><td class="mono">rate_group.concurrency</td><td>int · 可选</td><td class="mono">2</td><td>分组内并发请求数上限（范围 0~16，首次建组 0 按 2 处理，建组存储时最小 1）</td></tr>
                <tr><td class="mono">rate_limit.when</td><td>条件列表 · 可选</td><td>空（不做限流特征检测）</td><td>列表中<strong>任意一项（OR）命中</strong>即判定限流；每一项内部可组合 <code>status</code>（int 数组）、<code>headers</code>（map）、<code>json</code>（map，gjson 路径）三种条件，<strong>同一项内非空的条件是 AND 关系</strong>，且该项至少要填一种条件</td></tr>
                <tr><td class="mono">headers / json 匹配值</td><td>string</td><td>精确相等</td><td>headers 键名大小写不敏感；值支持 <code>*</code> 通配（如 <code>"0"</code>、<code>"*rate limit*"</code>）。json 条件若响应非合法 JSON 则该项不命中</td></tr>
                <tr><td class="mono">rate_limit.retry_after_header</td><td>string · 可选</td><td class="mono">Retry-After</td><td>冷却时长第一优先级：从该响应头读取等待时长，支持秒数（如 "60"）或标准 HTTP 日期</td></tr>
                <tr><td class="mono">rate_limit.reset_at_header</td><td>string · 可选</td><td>空</td><td>冷却时长第二优先级（当 Retry-After 未给出有效正数时）：Unix 时间戳（秒或毫秒，自动识别），计算到该时刻的距离并自动加 5 秒余量</td></tr>
                <tr><td class="mono">rate_limit.default_cooldown</td><td>string · 可选</td><td class="mono">15m</td><td>前两者都取不到时的兜底冷却时长。支持 Go 时长格式（如 <code>30s</code>、<code>15m</code>、<code>2h</code>）或纯数字秒字符串（如 <code>"900"</code>）</td></tr>
              </tbody>
            </table>
          </div>
          <p class="muted doc-note">
            限流保护机制说明：
            <br />① 计算出的冷却时长会被夹在 <strong>10 秒 ~ 24 小时</strong> 之间（防误配成 0 秒连刷或封禁几天）。<code>rate_limit</code> 判定优先于 <code>match.status</code>，所以 429/403 不会报普通错误而是正确进入冷却。
            <br />② 命中后把冷却截止时间写入数据库 <code>pull_rate_groups.cooldown_until</code>（重启服务不丢），组内所有任务共享冷却；冷却期间同组其他定时任务不发 HTTP 请求，直接顺延到冷却结束。管理员可在「拉取分组」页手动「清除冷却」。
            <br />③ 除了 YAML 限流检测，每个拉取分组还有<strong>共享的每分钟令牌桶、每小时滑动窗口、并发槽上限</strong>（即使没写 rate_limit 也在生效），另有全局 8 并发安全阀。响应体硬上限 1MB，超出直接丢弃报错。
          </p>
        </section>

        <section data-doc-sec="results" class="doc-sec">
          <h4 class="doc-subtitle">7. 运行结果状态与版本基线更新规则</h4>
          <div class="table-wrap">
            <table class="doc-param-table">
              <thead><tr><th>result 值</th><th>含义</th><th>是否推送</th><th>是否更新 last_version</th></tr></thead>
              <tbody>
                <tr><td class="mono">first_run</td><td>首次运行且未开启「首次运行也推送」，已记录版本基线</td><td>否</td><td>是（写入当前 version）</td></tr>
                <tr><td class="mono">new_version</td><td>按 compare 规则检测到新版本（或开启首跑推送后的首跑），推送成功</td><td>是</td><td>是（推送成功后才写入）</td></tr>
                <tr><td class="mono">unchanged</td><td>版本未变化或 semver 不比旧版大</td><td>否</td><td>保持原值（已是新版本）</td></tr>
                <tr><td class="mono">not_modified</td><td>远端返回 304 Not Modified（ETag 未变），未重新解析</td><td>否</td><td>保持原值（不占 GitHub API 配额）</td></tr>
                <tr><td class="mono">rate_limited</td><td>命中 YAML rate_limit 规则，分组进入冷却</td><td>否</td><td>不变，定时任务顺延到冷却结束后</td></tr>
                <tr><td class="mono">throttled</td><td>分组冷却期、每分钟/每小时预算耗尽或并发槽已满，本次未发请求</td><td>否</td><td>不变，按预计恢复时间顺延</td></tr>
                <tr><td class="mono">test_push</td><td>手动点击「发送测试推送」强制推送一条</td><td>是</td><td><strong>不变</strong>（也不写 pull_runs、不带 ETag）</td></tr>
                <tr><td class="mono">preview</td><td>试运行 / 草稿预览成功</td><td>否</td><td>不变（纯内存预览，不写任务状态和历史）</td></tr>
                <tr><td class="mono">error</td><td>网络失败、被 SSRF 拦截、非 match 状态码、JSON 非法、提取为空、缺参数或推送失败</td><td>否</td><td><strong>不变</strong>（下次到点仍会重试同一新版本）</td></tr>
              </tbody>
            </table>
          </div>
          <p class="muted doc-note">
            ETag 与调度细节：首次/正常拉取成功后保存 ETag 和 Last-Modified；下次定时运行自动带 <code>If-None-Match</code> / <code>If-Modified-Since</code>。发生 error 时保留旧 ETag，避免把错误页的 ETag 缓存下来导致后续永远 304。点击后台「立即运行」相当于手动运行：按正常规则判断推送、更新基线，但保留原计划的下次定时时间不变（限流顺延除外）。推送走幂等键去重（定时任务按任务ID+计划触发时间+版本哈希生成），只有推送成功才提交版本基线。
          </p>
        </section>

        <section data-doc-sec="security" class="doc-sec">
          <h4 class="doc-subtitle">8. 定时调度与 SSRF / 安全限制</h4>
          <div class="table-wrap">
            <table class="doc-param-table">
              <thead><tr><th>项目</th><th>规则说明</th></tr></thead>
              <tbody>
                <tr><td>cron 与时区</td><td>标准 5 段 cron（<code>分 时 日 月 周</code>，如 <code>0 9 * * *</code> 每天 09:00、<code>*/30 * * * *</code> 每 30 分钟）。未来 48 次触发的最小间隔必须 <strong>≥ 5 分钟</strong>（防止过密打爆 API）。时区填 IANA 名称（默认 <code>Asia/Shanghai</code>），支持夏令时地区</td></tr>
                <tr><td>停机错过任务</td><td>服务重启时，停机期间错过超过 5 分钟的到期任务不会开机集中补跑，而是顺延到下一个正常 cron 时间点</td></tr>
                <tr><td>SSRF 防护</td><td>默认拦截 <code>config.yml</code> 中 <code>pull_blocked_cidrs</code> 列出的私网、回环、链路本地（含云元数据 169.254.169.254）、CGNAT（100.64.0.0/10）等地址；域名解析后直连校验通过的 IP（防 DNS Rebinding）；不使用系统 HTTP_PROXY 环境代理；最多跟随 <strong>3 次</strong>重定向且逐跳校验协议和 IP</td></tr>
                <tr><td>内网/HTTP 调试</td><td>拉 http:// 需在模板设 <code>request.allow_http: true</code>；拉内网 IP 还需把对应网段从 <code>pull_blocked_cidrs</code> 移除（或设 <code>pull_allow_private_targets: true</code>）并重启服务端</td></tr>
                <tr><td>Token 与错误脱敏</td><td>auth_token 仅保存在服务端数据库，接口只返回 has_token 布尔值，永不输出 Token 原文；错误信息和响应摘要中的 Token 出现位置会被替换为 <code>***</code>；试运行与测试请求不落任务状态</td></tr>
              </tbody>
            </table>
          </div>
        </section>

        <div class="actions mt16" style="justify-content:flex-end"><button type="button" class="btn" @click="showDocs = false">关闭</button></div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { api, toast, fmtTime, copyText } from '../api.js'
import GroupMultiSelect from '../GroupMultiSelect.vue'
import Pager from '../Pager.vue'

const subTabs = [
  { key: 'tasks', label: '订阅任务' },
  { key: 'groups', label: '拉取分组（限流）' },
  { key: 'sources', label: '源模板（YAML）' },
]
const subTab = ref('tasks')
const tasks = ref([])
const taskTotal = ref(0)
const taskPage = ref(1)
const rateGroups = ref([])
const rateGroupTotal = ref(0)
const rateGroupPage = ref(1)
const allRateGroups = ref([])
const sources = ref([])
const sourceTotal = ref(0)
const sourcePage = ref(1)
const allSources = ref([])
const deviceGroups = ref([])
const nowMs = ref(Date.now())
const showDocs = ref(false)
const docTab = ref('full')
const docModalRef = ref(null)

const cronPreset = ref('')
const taskModal = ref(null)
const taskForm = ref(emptyTaskForm())
const groupModal = ref(null)
const groupForm = ref({ name: '', per_minute: 30, per_hour: 0, concurrency: 2 })
const sourceModal = ref(null)
const sourceForm = ref({ name: '', yaml: '' })
const previewForm = ref({ paramsJSON: '{}', auth_token: '', rate_group_id: 0, baseline_version: '' })
const previewResult = ref(null)
const testResult = ref(null)
const historyModal = ref(null)
const historyItems = ref([])
const historyTotal = ref(0)
const historyPage = ref(1)
const saveBusy = ref(false)
const testBusy = ref(false)
const previewBusy = ref(false)
const actionBusy = ref({})

const selectedSource = computed(() => allSources.value.find(s => s.id === taskForm.value.source_id) || sources.value.find(s => s.id === taskForm.value.source_id))
const selectedSourceHints = computed(() => selectedSource.value?.params_hint || [])

const docSections = [
  { id: 'examples', label: '完整示例' },
  { id: 'request', label: 'request 请求' },
  { id: 'extract', label: 'match / extract 提取' },
  { id: 'output', label: 'compare / output' },
  { id: 'vars', label: '变量与过滤器' },
  { id: 'ratelimit', label: '限流与分组' },
  { id: 'results', label: '结果与基线' },
  { id: 'security', label: '调度与安全' },
]

const fullReferenceYAML = `# ============================================================
# 源模板全字段参考模板（所有字段均有效，可按需删减；最少只需 name + request.url）
# ============================================================
version: 1                        # 模板版本号，仅支持 1（可省略，默认 1）
name: 全字段参考源                 # 模板名称（必填，最长 64 字符）
type: http                        # 类型，仅支持 http（可省略，默认 http）

request:
  method: POST                    # GET / POST / PUT / HEAD / PATCH（默认 GET）
  url: "https://api.example.com/repos/{{ params.owner }}/{{ params.repo }}/releases"
  headers:
    Content-Type: "application/json"
    Accept: "application/json"
    Authorization: "Bearer {{ auth_token }}"   # auth_token 为空时该头自动省略
  # body 仅 POST/PUT/PATCH 生效；以下 YAML 字典自动转 JSON（也可改为 |- 多行字符串或表单字符串）：
  body:
    owner: "{{ params.owner }}"
    channel: "{{ params.channel | default('stable') }}"
    page: 1
  timeout_seconds: 15             # 请求超时秒数，整数 1~30（默认 10）
  allow_http: false               # true 允许 http:// 明文（默认 false 仅 https://；内网 IP 仍受服务端黑名单约束）

match:
  status: [200]                   # 允许的 HTTP 状态码列表（默认 [200]）
  json_equals:                    # 可选：业务字段精确校验（全部相等才算通过，要求合法 JSON）
    code: "0"

extract:                          # 每个字段在 json / regex / header 中三选一；必须有 version 字段
  version:
    json: "data.0.tag_name"       # gjson 路径：如 data.list.0.tag_name
    max_bytes: 200                # 单字段最大字节数 0~8192（默认 4000，UTF-8 安全截断）
  release_name:
    json: "data.0.name"
  release_url:
    json: "data.0.html_url"
  notes:
    regex: '([\\s\\S]+)'          # 正则写法：有捕获组取第 1 个括号内容，无捕获组取整体匹配
    from: "data.0.body"           # 可选：另一个 extract 字段名，或 gjson 路径；省略则对整个响应匹配
    max_bytes: 1500
  server_tag:
    header: "X-Server-Tag"        # 另一种写法：从响应头提取（大小写不敏感）
    max_bytes: 200

compare:
  mode: change                    # change（变化即推，默认）| semver（新版本号更大才推）

output:
  title: "{{ params.owner }}/{{ params.repo }} 更新到 {{ version }}"
  body: "{{ release_name }}\\n\\n{{ notes }}"
  click_url: "{{ release_url }}"  # 仅保留 https:// 开头且 ≤2000 字节的链接
  priority: 3                     # 1~5，默认 3（1-2 静默，3 普通，4 高优，5 紧急）
  tag: "rel-{{ params.repo }}"    # 相同 tag 覆盖系统栏旧通知（仅保留字母数字及 -_.:，最长 64 字节）

rate_group:                       # 可选：任务选「自动使用模板默认分组」时按名称查/建分组
  name: "通用默认"                # 分组名（默认「默认拉取分组」）
  per_minute: 30                  # 每分钟令牌桶（首次建组初始值，默认 30）
  per_hour: 0                     # 每小时滑动窗口上限（首次建组初始值，0 不限）
  concurrency: 2                  # 组内并发上限（范围 0~16，默认 2）

rate_limit:                       # 可选：YAML 限流检测，命中后整个拉取分组进入冷却
  when:                           # 多项之间 OR（命中任一即可）；同一项内非空条件之间 AND
    - status: [429]
    - status: [403]
      headers:
        X-RateLimit-Remaining: "0"
    - status: [403]
      json:
        message: "*rate limit*"   # 支持 * 通配（YAML 中 * 开头的值要加引号）
  retry_after_header: "Retry-After"       # 冷却来源 1：响应头（秒数或 HTTP 日期）
  reset_at_header: "X-RateLimit-Reset"    # 冷却来源 2：Unix 秒/毫秒时间戳响应头（+5s 余量）
  default_cooldown: "15m"                 # 冷却来源 3：兜底时长（15m / 30s / "900" 秒，夹在 10s~24h）
`

const docExamples = computed(() => [
  { key: 'full', label: '全字段参考模板', yaml: fullReferenceYAML },
  { key: 'get', label: '极简 GET', yaml: examples.get.yaml },
  { key: 'post', label: 'POST JSON（字典 body）', yaml: examples.post.yaml },
  { key: 'form', label: 'POST 表单', yaml: examples.form.yaml },
  { key: 'regex', label: 'HTML/文本正则提取', yaml: examples.regex.yaml },
])

const activeDocExample = computed(() => docExamples.value.find(e => e.key === docTab.value) || docExamples.value[0])

function openDocs() {
  docTab.value = 'full'
  showDocs.value = true
}

function jumpDoc(id) {
  const root = docModalRef.value
  if (!root) return
  const el = root.querySelector(`[data-doc-sec="${id}"]`)
  if (el) el.scrollIntoView({ behavior: 'smooth', block: 'start' })
}

function applyDocExample() {
  if (!sourceModal.value || sourceModal.value.readonly) return
  const ex = activeDocExample.value
  sourceForm.value.yaml = ex.yaml
  const preset = [examples.get, examples.post, examples.form, examples.regex].find(p => p.yaml === ex.yaml)
  if (preset) previewForm.value.paramsJSON = JSON.stringify(preset.previewParams, null, 2)
  toast('示例已填入下方编辑器，关闭文档后可修改并试运行', 'success')
  showDocs.value = false
}

function emptyTaskForm() {
  return {
    source_id: 0, name: '', paramValues: {}, auth_token: '', clear_token: false,
    cron: '0 9 * * *', timezone: 'Asia/Shanghai', rate_group_id: 0,
    group_ids: [], notify_on_first_run: false, enabled: true,
  }
}

function paramPlaceholder(p) {
  if (p === 'owner') return '如 cli'
  if (p === 'repo') return '如 cli'
  if (p === 'project') return '如 gitlab-org/gitlab 或项目 ID'
  if (p === 'api_base') return '可选，默认用模板内置官方地址'
  return '必填'
}

function shortParams(params) {
  if (!params) return ''
  if (params.owner && params.repo) return `${params.owner}/${params.repo}`
  const entries = Object.entries(params).filter(([k]) => k !== 'app' && k !== 'tag' && k !== 'file_pattern')
  return entries.map(([k, v]) => `${k}=${v}`).join(' ')
}

function cronLabel(cron) {
  const parts = String(cron || '').trim().split(/\s+/)
  if (parts.length !== 5) return cron || '—'
  const [m, h, dom, mon, dow] = parts
  if (dom === '*' && mon === '*' && dow === '*') {
    if (/^\d+$/.test(m) && /^\d+$/.test(h)) return `每天 ${h.padStart(2, '0')}:${m.padStart(2, '0')}`
    if (m.startsWith('*/') && h === '*') return `每 ${m.slice(2)} 分钟`
    if (/^\d+$/.test(m) && h.startsWith('*/')) return `每 ${h.slice(2)} 小时`
    if (/^\d+$/.test(m) && h === '*') return `每小时第 ${m} 分`
  }
  return cron
}

function shortNextTime(ms) {
  if (!ms) return '—'
  const d = new Date(ms)
  const pad = n => String(n).padStart(2, '0')
  const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`
  if (d.toDateString() === new Date().toDateString()) return hm
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${hm}`
}

function taskStatus(t) {
  if (!t.enabled) return { text: '已停用', cls: '' }
  if (t.running) return { text: '运行中', cls: 'blue' }
  if (!t.last_status) return { text: '已启用', cls: 'green' }
  return { text: statusLabel(t.last_status), cls: statusBadgeClass(t.last_status) }
}

function firstGroupName(ids) {
  const names = deviceGroupNames(ids)
  return names[0] || '—'
}
function extraGroupCount(ids) {
  return Math.max(0, deviceGroupNames(ids).length - 1)
}
function allGroupNamesTitle(ids) {
  return deviceGroupNames(ids).join('、')
}

function rateGroupName(id) {
  return (allRateGroups.value.find(g => g.id === id) || rateGroups.value.find(g => g.id === id))?.name || ('分组 #' + id)
}

function groupNameInYaml(yml) {
  const m = String(yml || '').match(/rate_group:\s*\n\s*name:\s*["']?([^"'\n]+)["']?/)
  return m ? m[1].trim() : '—'
}

function deviceGroupNames(ids) {
  return (ids || []).map(id => deviceGroups.value.find(g => g.id === id)?.name || ('#' + id))
}

function statusBadgeClass(st) {
  if (st === 'new_version' || st === 'test_push') return 'green'
  if (st === 'rate_limited' || st === 'throttled') return 'amber'
  if (st === 'error') return 'red'
  return 'blue'
}

function statusLabel(st) {
  return {
    first_run: '已记录版本', new_version: '已推送更新', unchanged: '无变化',
    not_modified: '无变化', rate_limited: '触发限流', throttled: '排队等待',
    error: '出错', test_push: '测试推送', preview: '试运行',
  }[st] || st
}

async function loadTasks() {
  const reqPage = taskPage.value
  try {
    const res = await api(`/admin/api/pull/tasks?page=${reqPage}&page_size=20`)
    if (reqPage !== taskPage.value) return
    const items = res.items || []
    const total = res.total || 0
    taskTotal.value = total
    if (!items.length && reqPage > 1) {
      taskPage.value = Math.max(1, Math.ceil(total / 20))
      return loadTasks()
    }
    tasks.value = items
  } catch (e) { toast(e.message, 'error') }
}
async function loadRateGroups() {
  const reqPage = rateGroupPage.value
  try {
    const res = await api(`/admin/api/pull/groups?page=${reqPage}&page_size=20`)
    if (reqPage !== rateGroupPage.value) return
    const items = res.items || []
    const total = res.total || 0
    rateGroupTotal.value = total
    if (!items.length && reqPage > 1) {
      rateGroupPage.value = Math.max(1, Math.ceil(total / 20))
      return loadRateGroups()
    }
    rateGroups.value = items
  } catch (e) { toast(e.message, 'error') }
}
async function loadAllRateGroups() {
  try { allRateGroups.value = (await api('/admin/api/pull/groups?page_size=500')).items || [] } catch (e) { toast(e.message, 'error') }
}
async function loadSources() {
  const reqPage = sourcePage.value
  try {
    const res = await api(`/admin/api/pull/sources?page=${reqPage}&page_size=20`)
    if (reqPage !== sourcePage.value) return
    const items = res.items || []
    const total = res.total || 0
    sourceTotal.value = total
    if (!items.length && reqPage > 1) {
      sourcePage.value = Math.max(1, Math.ceil(total / 20))
      return loadSources()
    }
    sources.value = items
  } catch (e) { toast(e.message, 'error') }
}
async function loadAllSources() {
  try { allSources.value = (await api('/admin/api/pull/sources?page_size=500')).items || [] } catch (e) { toast(e.message, 'error') }
}
async function loadDeviceGroups() {
  try { deviceGroups.value = (await api('/admin/api/groups?page_size=500')).items || [] } catch (e) { toast(e.message, 'error') }
}
function refreshRateGroups() {
  return Promise.all([loadRateGroups(), loadAllRateGroups()])
}
function refreshTasksAndGroups() {
  return Promise.all([loadTasks(), refreshRateGroups()])
}
function onTaskPageChange(p) { taskPage.value = p; loadTasks() }
function onRateGroupPageChange(p) { rateGroupPage.value = p; loadRateGroups() }
function onSourcePageChange(p) { sourcePage.value = p; loadSources() }

function buildParamsObject() {
  const out = {}
  for (const [k, v] of Object.entries(taskForm.value.paramValues || {})) {
    if (String(v).trim() !== '') out[k] = v
  }
  return out
}

function openCreateTask() {
  loadAllSources()
  loadAllRateGroups()
  const src = allSources.value[0] || sources.value[0]
  const f = emptyTaskForm()
  f.source_id = src ? src.id : 0
  if (deviceGroups.value.length) {
    const def = deviceGroups.value.find(g => g.is_default) || deviceGroups.value[0]
    f.group_ids = [def.id]
  }
  taskForm.value = f
  cronPreset.value = '0 9 * * *'
  testResult.value = null
  taskModal.value = { id: 0, has_token: false }
  onTaskSourceChange(true)
}

function onTaskSourceChange(keepName = false) {
  const src = selectedSource.value
  if (!src) return
  const pv = {}
  for (const p of src.params_hint || []) {
    pv[p] = taskForm.value.paramValues?.[p] ?? ''
  }
  taskForm.value.paramValues = pv
  if (!keepName && !taskModal.value?.id) {
    taskForm.value.name = ''
  }
}

function openEditTask(t) {
  const f = emptyTaskForm()
  f.source_id = t.source_id
  f.name = t.name
  f.paramValues = { ...(t.params || {}) }
  f.cron = t.cron
  f.timezone = t.timezone
  f.rate_group_id = t.rate_group_id
  f.group_ids = [...(t.group_ids || [])]
  f.notify_on_first_run = !!t.notify_on_first_run
  f.enabled = !!t.enabled
  taskForm.value = f
  cronPreset.value = ''
  testResult.value = null
  taskModal.value = { id: t.id, has_token: !!t.has_token }
}

async function saveTask() {
  saveBusy.value = true
  try {
    const payload = {
      source_id: taskForm.value.source_id,
      name: taskForm.value.name,
      params: buildParamsObject(),
      auth_token: taskForm.value.auth_token,
      clear_token: taskForm.value.clear_token,
      cron: taskForm.value.cron,
      timezone: taskForm.value.timezone,
      rate_group_id: taskForm.value.rate_group_id,
      group_ids: taskForm.value.group_ids,
      notify_on_first_run: taskForm.value.notify_on_first_run,
      enabled: taskForm.value.enabled,
    }
    if (taskModal.value.id) {
      await api(`/admin/api/pull/tasks/${taskModal.value.id}/update`, 'POST', payload)
      toast('订阅任务已保存', 'success')
    } else {
      await api('/admin/api/pull/tasks', 'POST', payload)
      toast('订阅任务已创建', 'success')
    }
    taskModal.value = null
    await refreshTasksAndGroups()
  } catch (e) {
    toast(e.message, 'error')
  } finally {
    saveBusy.value = false
  }
}

async function testTask(push) {
  testBusy.value = true
  testResult.value = null
  try {
    const id = taskModal.value.id
    const body = {
      params: buildParamsObject(),
      auth_token: taskForm.value.auth_token,
      clear_token: taskForm.value.clear_token,
      group_ids: taskForm.value.group_ids,
      push,
    }
    let res
    if (id) {
      res = await api(`/admin/api/pull/tasks/${id}/test`, 'POST', body)
    } else {
      if (push) {
        toast('测试推送请先保存任务，或在已有任务上操作', 'info')
        testBusy.value = false
        return
      }
      res = await api('/admin/api/pull/preview', 'POST', {
        source_id: taskForm.value.source_id,
        params: body.params,
        auth_token: taskForm.value.auth_token,
        rate_group_id: taskForm.value.rate_group_id,
      })
    }
    testResult.value = res
  } catch (e) {
    testResult.value = { ok: false, message: e.message }
  } finally {
    testBusy.value = false
  }
}

async function runTask(t) {
  actionBusy.value = { ...actionBusy.value, [t.id]: 'run' }
  try {
    const res = await api(`/admin/api/pull/tasks/${t.id}/run`, 'POST', {})
    toast(res.result?.message || '运行完成', res.result?.ok ? 'success' : 'error')
    await refreshTasksAndGroups()
  } catch (e) {
    toast(e.message, 'error')
  } finally {
    actionBusy.value = { ...actionBusy.value, [t.id]: '' }
  }
}

async function toggleTask(t) {
  try {
    await api(`/admin/api/pull/tasks/${t.id}/update`, 'POST', {
      source_id: t.source_id, name: t.name, params: t.params || {},
      cron: t.cron, timezone: t.timezone, rate_group_id: t.rate_group_id,
      group_ids: t.group_ids || [], notify_on_first_run: !!t.notify_on_first_run, enabled: !t.enabled,
    })
    await loadTasks()
  } catch (e) { toast(e.message, 'error') }
}

async function removeTask(t) {
  if (!window.confirm(`确定删除订阅任务「${t.name}」？其运行历史也会一并删除。`)) return
  try {
    await api(`/admin/api/pull/tasks/${t.id}/delete`, 'POST', {})
    toast('已删除', 'success')
    await refreshTasksAndGroups()
  } catch (e) { toast(e.message, 'error') }
}

async function openHistory(t) {
  historyModal.value = t
  historyPage.value = 1
  await loadHistory()
}

async function loadHistory() {
  const t = historyModal.value
  if (!t) return
  const reqPage = historyPage.value
  try {
    const res = await api(`/admin/api/pull/tasks/${t.id}/runs?page=${reqPage}&page_size=20`)
    if (!historyModal.value || historyModal.value.id !== t.id || reqPage !== historyPage.value) return
    historyItems.value = res.items || []
    historyTotal.value = res.total || 0
  } catch (e) { toast(e.message, 'error') }
}

function onHistoryPageChange(p) {
  historyPage.value = p
  loadHistory()
}

function applyCronPreset() {
  if (cronPreset.value) taskForm.value.cron = cronPreset.value
}

function openCreateGroup() {
  groupForm.value = { name: '', per_minute: 30, per_hour: 0, concurrency: 2 }
  groupModal.value = { id: 0 }
}
function openEditGroup(g) {
  groupForm.value = { name: g.name, per_minute: g.per_minute, per_hour: g.per_hour, concurrency: g.concurrency }
  groupModal.value = { id: g.id }
}
async function saveGroup() {
  try {
    const body = {
      name: groupForm.value.name,
      per_minute: Number(groupForm.value.per_minute),
      per_hour: Number(groupForm.value.per_hour),
      concurrency: Number(groupForm.value.concurrency),
    }
    if (!Number.isInteger(body.per_minute) || !Number.isInteger(body.per_hour) || !Number.isInteger(body.concurrency)) {
      toast('配额必须为整数', 'error')
      return
    }
    if (groupModal.value.id) {
      await api(`/admin/api/pull/groups/${groupModal.value.id}/update`, 'POST', body)
    } else {
      await api('/admin/api/pull/groups', 'POST', body)
    }
    groupModal.value = null
    toast('拉取分组已保存', 'success')
    await refreshTasksAndGroups()
  } catch (e) { toast(e.message, 'error') }
}
async function clearCooldown(g) {
  try {
    await api(`/admin/api/pull/groups/${g.id}/clear-cooldown`, 'POST', {})
    toast('已清除该分组冷却状态', 'success')
    await refreshRateGroups()
  } catch (e) { toast(e.message, 'error') }
}
async function removeGroup(g) {
  if (!window.confirm(`确定删除拉取分组「${g.name}」？（组内有订阅任务时无法删除）`)) return
  try {
    await api(`/admin/api/pull/groups/${g.id}/delete`, 'POST', {})
    toast('已删除', 'success')
    await refreshRateGroups()
  } catch (e) { toast(e.message, 'error') }
}

const defaultCustomYAML = `# 极简模板：不写的字段都有默认值（match 默认 200，compare 默认 change，可省略 rate_group）
name: 自定义版本订阅

# ===== GET 示例（当前生效）=====
request:
  method: GET
  url: "https://api.github.com/repos/{{ params.owner }}/{{ params.repo }}/releases/latest"
  headers:
    Authorization: "Bearer {{ auth_token }}"   # 不需要鉴权可删掉这行

# ===== POST 示例（要用 POST 时，删除或注释掉上面 5 行 request 块，再把下面各行开头的 # 去掉即可）=====
#request:
#  method: POST
#  url: "https://api.example.com/query"
#  headers:
#    Content-Type: "application/json"
#    Authorization: "Bearer {{ auth_token }}"
#  body:                                        # 直接写 YAML 字典，后端自动转 JSON 请求包
#    project: "{{ params.project }}"            # 注意：字典里的模板变量要套双引号
#    channel: "{{ params.channel | default('stable') }}"
#    page: 1
#
#  如果不写 YAML 字典，body 也可以写成原始字符串（注意保持上面 body 字段缩进一致）：
#  body: |-
#    {"project": "{{ params.project }}", "page": 1}

extract:
  version: { json: tag_name }      # 写非 GitHub 接口时改成对应的版本字段路径，如 data.version
  # notes: { json: body, max_bytes: 1500 }   # 可选：把正文说明提取到 {{ notes }}

output:
  title: "仓库有新版本 {{ version }}"
  # body: "{{ notes }}"
`

const examples = {
  get: {
    name: '极简 GET 示例',
    previewParams: { owner: 'cli', repo: 'cli' },
    yaml: `name: 极简 GET 示例
request:
  url: "https://api.github.com/repos/{{ params.owner }}/{{ params.repo }}/releases/latest"
  headers:
    Authorization: "Bearer {{ auth_token }}"   # 公开仓库可不填 Token

extract:
  version: { json: tag_name }
  notes: { json: body, max_bytes: 1000 }

output:
  title: "{{ params.owner }}/{{ params.repo }} 更新到 {{ version }}"
  body: "{{ notes }}"
`,
  },
  post: {
    name: 'POST JSON 示例',
    previewParams: { project: 'my-app', channel: 'stable' },
    yaml: `name: POST JSON 示例
# 默认用公共回显接口 https://httpbin.org/post 演示：它会把收到的 JSON body 原样放在返回的 json 字段里。
# 接入自己的接口时，把 url、body 和 extract 改成你的接口字段即可。
request:
  method: POST
  url: "https://httpbin.org/post"
  headers:
    Content-Type: "application/json"
    Authorization: "Bearer {{ auth_token }}"   # 不需要鉴权可删掉
  body:                                        # 直接写 YAML 字典，后端自动转 JSON；也可写 body: |- 原样字符串
    project: "{{ params.project }}"
    channel: "{{ params.channel | default('stable') }}"
    page: 1

match:
  status: [200]

extract:
  version: { json: json.channel }              # 从回显的 body 里取字段验证效果（正式接口换成 data.version 之类）
  project: { json: json.project }

output:
  title: "{{ project }} 频道 {{ version }}"
  body: "POST 请求成功，服务端回显频道为 {{ version }}"
`,
  },
  form: {
    name: 'POST 表单示例',
    previewParams: { channel: 'stable' },
    yaml: `name: POST 表单示例
# application/x-www-form-urlencoded 表单包：body 直接写拼好的字符串，参数用 urlencode 转义
request:
  method: POST
  url: "https://httpbin.org/post"
  headers:
    Content-Type: "application/x-www-form-urlencoded"
  body: "channel={{ params.channel | urlencode }}&page=1"

extract:
  version: { json: form.channel }

output:
  title: "表单回显 channel={{ version }}"
`,
  },
  regex: {
    name: '正则提取网页/文本示例',
    previewParams: {},
    yaml: `name: 正则提取示例
# 响应不是 JSON（HTML 网页或纯文本）时，用 regex 提取；有括号捕获组时取第 1 个括号里的内容
request:
  url: "https://example.com"        # 换成目标网页或纯文本接口地址

extract:
  version:
    regex: '([0-9]+\\.[0-9]+\\.[0-9]+)'   # 匹配页面中第一个 x.y.z 版本号（如 1.2.3）
    max_bytes: 100

output:
  title: "网页版本更新：{{ version }}"
`,
  },
}

function applyExample(ex) {
  if (sourceForm.value.yaml && !window.confirm('用该示例覆盖当前编辑器中的 YAML 内容？')) return
  sourceForm.value = { name: ex.name, yaml: ex.yaml }
  previewForm.value.paramsJSON = JSON.stringify(ex.previewParams, null, 2)
  previewResult.value = null
}

function openNewSource() {
  sourceForm.value = { name: '自定义版本订阅', yaml: defaultCustomYAML }
  resetPreviewForm()
  previewForm.value.paramsJSON = JSON.stringify({ owner: 'cli', repo: 'cli' }, null, 2)
  sourceModal.value = { mode: 'create', readonly: false, title: '新建自定义源模板' }
}

function openSourceEditor(s, copy) {
  sourceForm.value = { name: copy ? s.name + ' 副本' : s.name, yaml: s.yaml }
  resetPreviewForm()
  const pv = {}
  for (const p of s.params_hint || []) pv[p] = ''
  if (pv.owner === '') pv.owner = 'cli'
  if (pv.repo === '') pv.repo = 'cli'
  previewForm.value.paramsJSON = JSON.stringify(pv, null, 2)
  sourceModal.value = {
    id: s.id,
    mode: copy ? 'copy' : (s.is_builtin ? 'builtin' : 'edit'),
    readonly: s.is_builtin && !copy,
    title: copy ? `另存副本 · 基于 ${s.name}` : s.name,
  }
}

function resetPreviewForm() {
  previewForm.value = { paramsJSON: '{}', auth_token: '', rate_group_id: 0, baseline_version: '' }
  previewResult.value = null
}

async function runPreview() {
  let params
  try {
    params = JSON.parse(previewForm.value.paramsJSON || '{}')
    if (!params || typeof params !== 'object' || Array.isArray(params)) throw new Error('需为 JSON 对象')
  } catch (e) {
    toast('测试参数 JSON 格式错误：' + e.message, 'error')
    return
  }
  previewBusy.value = true
  previewResult.value = null
  try {
    previewResult.value = await api('/admin/api/pull/preview', 'POST', {
      yaml: sourceForm.value.yaml,
      params,
      auth_token: previewForm.value.auth_token,
      rate_group_id: previewForm.value.rate_group_id,
      baseline_version: previewForm.value.baseline_version,
    })
  } catch (e) {
    previewResult.value = { ok: false, message: e.message }
  } finally {
    previewBusy.value = false
  }
}

async function saveSource(asNew) {
  saveBusy.value = true
  try {
    if (asNew) {
      await api('/admin/api/pull/sources', 'POST', { name: sourceForm.value.name, yaml: sourceForm.value.yaml })
      toast('已保存为自定义源模板', 'success')
    } else {
      await api(`/admin/api/pull/sources/${sourceModal.value.id}/update`, 'POST', { name: sourceForm.value.name, yaml: sourceForm.value.yaml })
      toast('源模板已更新（使用该模板的现有订阅下次拉取自动生效）', 'success')
    }
    sourceModal.value = null
    await Promise.all([loadSources(), loadAllSources()])
  } catch (e) {
    toast(e.message, 'error')
  } finally {
    saveBusy.value = false
  }
}

async function removeSource(s) {
  if (!window.confirm(`确定删除自定义源模板「${s.name}」？`)) return
  try {
    await api(`/admin/api/pull/sources/${s.id}/delete`, 'POST', {})
    toast('已删除', 'success')
    await Promise.all([loadSources(), loadAllSources()])
  } catch (e) { toast(e.message, 'error') }
}

let timer = null
onMounted(async () => {
  await Promise.all([loadTasks(), loadRateGroups(), loadAllRateGroups(), loadSources(), loadAllSources(), loadDeviceGroups()])
  timer = setInterval(() => {
    nowMs.value = Date.now()
    loadTasks()
    loadRateGroups()
    loadAllRateGroups()
  }, 15000)
})
onUnmounted(() => { if (timer) clearInterval(timer) })
</script>

<style scoped>
.subtabs { display: flex; gap: 8px; flex-wrap: wrap; }
.task-table { width: 100%; table-layout: fixed; }
.task-table th, .task-table td { padding: 8px; overflow: hidden; }
.task-table td.col-actions { white-space: nowrap; }
.task-table td.col-actions .btn-compact { padding: 4px 6px; font-size: 12px; }
.row-nowrap { flex-wrap: nowrap !important; gap: 4px; }
.cell-ellipsis { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.yaml-editor { font-size: 12.5px; line-height: 1.55; tab-size: 2; white-space: pre; overflow: auto; }
.doc-modal-mask { z-index: 1300; }
.doc-modal { max-width: 960px; max-height: 90vh; overflow-y: auto; }
.doc-head { display: flex; align-items: center; justify-content: space-between; margin-bottom: 14px; }
.doc-tabs { display: flex; gap: 6px; margin-bottom: 12px; flex-wrap: wrap; }
.doc-intro { font-size: 13px; line-height: 1.7; margin-bottom: 18px; }
.doc-sec { margin-bottom: 22px; scroll-margin-top: 12px; }
.doc-code-wrap { position: relative; margin-bottom: 8px; }
.doc-code {
  margin: 0; padding: 44px 14px 14px; border-radius: 8px; background: #0f172a; color: #e2e8f0;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; line-height: 1.6;
  white-space: pre-wrap; word-break: break-all; max-height: 460px; overflow: auto;
}
.doc-code-actions { position: absolute; top: 8px; right: 8px; z-index: 2; display: flex; gap: 6px; }
.doc-subtitle { margin: 0 0 10px; font-size: 14px; }
.doc-param-table td { font-size: 12px; vertical-align: top; line-height: 1.6; word-break: break-word; }
.doc-param-table td:nth-child(1) { white-space: nowrap; min-width: 110px; }
.doc-note { font-size: 12px; line-height: 1.75; margin: 8px 0 0; }
code.mono, .doc-param-table code { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
.result-box { padding: 10px 12px; border-radius: 8px; font-size: 13px; background: #fff; border: 1px solid #e2e8f0; }
.result-box.ok { border-color: #86efac; background: #f0fdf4; }
.result-box.err { border-color: #fca5a5; background: #fef2f2; }
.preview-body { white-space: pre-wrap; word-break: break-word; font-size: 12px; max-height: 180px; overflow: auto; background: rgba(255,255,255,.8); padding: 8px; border-radius: 6px; margin: 6px 0 0; }
</style>
