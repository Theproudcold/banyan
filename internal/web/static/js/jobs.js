  const wideJobs = matchMedia('(min-width: 1000px)');
  const tabs = [...by('drawer-tabs').querySelectorAll('[role="tab"]')];
  const stateNames = {
    pending: '等待分派', queued: '排队中', dispatched: '已分派', running: '运行中',
    cancelling: '取消中', succeeded: '已完成', failed: '失败', cancelled: '已取消',
    timed_out: '已超时', rejected: '已拒绝', skipped: '已跳过'
  };
  const kindNames = {
    command: '命令', sync: '同步', pipeline: '流水线', transfer: '文件传输',
    remote_agent: '远程 Agent', remote_codex: '远程 Codex',
    codex: 'Codex', plugin: '插件调用', plugin_call: '插件调用', git_sync: 'Git 同步'
  };
  const pendingCancels = new Set();
  const knownStreams = new Set();
  let jobs = [];
  let totalJobs = 0;
  let statusFilter = 'all';
  let detail;
  let lastJobID;
  const jobActive = job => ['dispatched', 'running', 'cancelling'].includes(job.status);
  const jobFailed = job => ['failed', 'timed_out', 'rejected'].includes(job.status);
  function jobFailureKind(job) {
    if (['timed_out', 'rejected'].includes(job.status)) return 'transport';
    if (job.status !== 'failed') return '';
    if (job.failure_kind) return job.failure_kind;
    return Number(job.exit_code) > 0 ? 'exit_code' : 'transport';
  }
  const jobExitedNonZero = job => jobFailureKind(job) === 'exit_code';
  const jobDeliveryFailed = job => jobFailureKind(job) === 'transport';
  const stateName = name => Object.hasOwn(stateNames, name) ? stateNames[name] : '未知状态';
  function jobStatusLabel(job) {
    switch (jobFailureKind(job)) {
      case 'transport': return '链路中断';
      case 'timeout': return '执行超时';
      case 'exec_error': return '远端无法启动';
      case 'exit_code': return '退出码 ' + job.exit_code;
      default: return stateName(job.status);
    }
  }
  function deliveryLinkText(job) {
    const names = {lan: '局域网直连', ipv6: 'IPv6 直连', p2p: '打洞直连', direct: '直连', bridge: '加密中继', ssh: 'SSH 穿透'};
    const label = names[job.delivery_path] || job.delivery_path || '';
    if (!label) return '';
    return job.delivery_path === 'bridge' && job.delivery_region ? label + ' · ' + job.delivery_region : label;
  }
  function deliverySummaryText(job) {
    const base = job.status === 'dispatched' ? '已派发 · 等待设备确认' :
      jobActive(job) ? '已送达 · 执行中' :
      jobDeliveryFailed(job) ? '链路中断 · 未收到回执' : '已送达并回传';
    const link = deliveryLinkText(job);
    return link ? base + '（' + link + '）' : base;
  }
  const kindName = kind => Object.hasOwn(kindNames, kind) ? kindNames[kind] : '任务';
  function jobTitle(job) {
    if (job.title || job.session?.title) return job.title || job.session.title;
    const kind = job.request?.kind;
    if (kind === 'remote_agent') return [kindName(kind), job.agent, job.model].filter(Boolean).join(' · ');
    return job.request?.command || job.plugin?.tool || kindName(kind);
  }
  const shortID = id => id.slice(0, 10);
  const imageIDs = job => job.plugin?.image_artifacts || [];
  const jobPath = id => '/api/jobs/' + encodeURIComponent(id);
  const artifactPath = (node, id) => '/api/artifacts/' + encodeURIComponent(node) + '/' + encodeURIComponent(id);
  function jobBadge(job) {
    const active = jobActive(job);
    const kind = jobFailureKind(job);
    const tone = kind === 'transport' ? 'bad' : kind || job.status === 'cancelling' ? 'warn' : active || job.status === 'succeeded' ? 'ok' : '';
    return badge(jobStatusLabel(job), tone, active, job.status === 'running');
  }
  function updateFilters() {
    const select = by('job-node-filter');
    const selected = select.value;
    const records = registrations();
    const names = new Map();
    for (const node of records) names.set(node.name, (names.get(node.name) || 0) + 1);
    const options = new Map(records.map(node => [node.node_id,
      node.name && names.get(node.name) > 1 ? node.name + ' · ' + node.node_id : node.name || node.node_id]));
    for (const job of jobs) if (job.node_id && !options.has(job.node_id)) options.set(job.node_id, job.node_id);
    if (selected && !options.has(selected)) options.set(selected, selected);
    const entries = [['', '全部设备'], ...options];
    if (select.options.length !== entries.length || entries.some(([id, name], i) =>
      select.options[i].value !== id || select.options[i].textContent !== name)) {
      select.replaceChildren(...entries.map(([id, name]) => {
        const option = make('option', name);
        option.value = id;
        return option;
      }));
      select.value = selected;
    }
    for (const control of by('job-status-filter').querySelectorAll('button')) {
      control.setAttribute('aria-pressed', control.dataset.filter === statusFilter);
    }
  }
  function viewNodeJobs(id, running = false) {
    by('node-detail').close();
    by('node-message').textContent = '';
    showSection(true);
    statusFilter = running ? 'active' : 'all';
    by('job-search').value = '';
    by('job-node-filter').value = id;
    updateFilters();
    renderJobs();
  }
  function renderJobs() {
    const body = by('jobs');
    const focusKey = body.contains(document.activeElement) && document.activeElement.dataset.focusKey;
    const node = by('job-node-filter').value;
    const query = by('job-search').value.trim().toLowerCase();
    const visible = dashboardJobs().filter(job => {
      if (node && job.node_id !== node) return false;
      if (statusFilter === 'active' && !jobActive(job)) return false;
      if (statusFilter === 'succeeded' && job.status !== 'succeeded') return false;
      if (statusFilter === 'failed' && !jobFailed(job)) return false;
      return !query || [jobTitle(job), job.agent, job.model, job.job_id, nodeName(job.node_id), job.node_id]
        .some(text => text?.toLowerCase().includes(query));
    });
    by('job-count').textContent = totalJobs > jobs.length
      ? '显示 ' + visible.length + ' 条 · 最近 ' + jobs.length + ' 条，共 ' + totalJobs + ' 条'
      : '显示 ' + visible.length + ' / ' + totalJobs + ' 条';
    body.replaceChildren(...visible.map(jobRow));
    if (!visible.length) {
      const row = make('tr');
      const cell = make('td', jobs.length ? '没有符合条件的任务。' : '还没有任务记录。', 'empty');
      cell.colSpan = 5;
      row.append(cell);
      body.append(row);
    }
    findFocus(body, focusKey)?.focus({preventScroll: true});
  }
  function jobRow(job) {
    const id = job.job_id;
    const row = make('tr');
    row.tabIndex = 0;
    row.dataset.jobId = id;
    row.dataset.focusKey = 'row:' + id;
    row.setAttribute('aria-haspopup', 'dialog');
    row.setAttribute('aria-controls', 'drawer');
    if (id === lastJobID) {
      row.dataset.selected = '';
      row.setAttribute('aria-current', 'true');
    }
    const defaultTab = jobActive(job) ? 'live' : 'summary';
    row.addEventListener('click', () => void openJob(job, defaultTab, row));
    row.addEventListener('keydown', event => {
      if (event.target === row && (event.key === 'Enter' || event.key === ' ')) {
        event.preventDefault();
        void openJob(job, defaultTab, row);
      }
    });
    const title = make('td');
    const code = make('span', shortID(id), 'job-id');
    code.title = id;
    title.append(make('span', jobTitle(job), 'job-title'), code);
    const state = make('td');
    state.append(jobBadge(job));
    const timing = make('td', undefined, 'job-timing numeric');
    timing.append(make('span', duration(job.duration_ms)), make('small', '节省 ' + size(job.saved_bytes)));
    const action = make('td');
    const controls = make('div', undefined, 'actions row-actions');
    function add(label, key, handler, className = 'quiet') {
      const control = button(label, event => {
        event.stopPropagation();
        handler(control);
      }, className);
      control.dataset.focusKey = key + ':' + id;
      control.setAttribute('aria-label', label + ' · ' + shortID(id));
      if (key !== 'cancel') control.setAttribute('aria-haspopup', 'dialog');
      controls.append(control);
      return control;
    }
    if (jobActive(job)) {
      add('实时', 'live', opener => void openJob(job, 'live', opener));
      add('取消', 'cancel', () => void cancelJob(job), 'danger').disabled = cannotCancel(job);
    } else {
      if (job.artifact_id) add('日志', 'log', opener => void openJob(job, 'log', opener));
      if (imageIDs(job).length) add('截图', 'images', opener => void openJob(job, 'images', opener));
      if (!controls.childElementCount) add('详情', 'summary', opener => void openJob(job, 'summary', opener));
    }
    action.append(controls);
    row.append(title, make('td', nodeName(job.node_id)), state, timing, action);
    return row;
  }
  function cannotCancel(job) {
    return job.status === 'cancelling' || pendingCancels.has(job.job_id);
  }
  async function cancelJob(job) {
    if (!jobActive(job) || cannotCancel(job)) return;
    if (!window.confirm('取消「' + jobTitle(job) + '」？将向 ' + nodeName(job.node_id) + ' 发送取消请求。')) return;
    const id = job.job_id;
    const scope = session;
    const target = detail?.job.job_id === id ? by('detail-error') : by('error');
    const focusKey = document.activeElement?.dataset.focusKey;
    pendingCancels.add(id);
    if (target === by('error')) delete target.dataset.source;
    target.textContent = '';
    renderJobs();
    if (detail?.job.job_id === id) renderDetailHeader(detail);
    try {
      const changed = await api(jobPath(id) + '/cancel', {method: 'POST'});
      if (scope.signal.aborted) return;
      stopPoll();
      jobs = jobs.map(entry => entry.job_id === id ? changed : entry);
      if (detail?.job.job_id === id) updateDetail(detail, changed);
      void refresh(true);
    } catch (error) {
      if (!scope.signal.aborted) report(error, target, '找不到该任务。');
    } finally {
      if (!scope.signal.aborted) {
        pendingCancels.delete(id);
        renderJobs();
        if (detail?.job.job_id === id) renderDetailHeader(detail);
        if (focusKey && document.activeElement === document.body) {
          const control = findFocus(by('jobs'), focusKey);
          (control && !control.disabled ? control : findFocus(by('jobs'), 'row:' + id))?.focus({preventScroll: true});
        }
      }
    }
  }

  function updateSelectedRow(id) {
    lastJobID = id;
    for (const row of by('jobs').querySelectorAll('[data-job-id]')) {
      const selected = row.dataset.jobId === id;
      row.toggleAttribute('data-selected', selected);
      if (selected) row.setAttribute('aria-current', 'true');
      else row.removeAttribute('aria-current');
    }
  }
  async function openJob(job, tab, opener) {
    const docked = wideJobs.matches && by('jobs').contains(opener);
    if (drawer.open && detail?.docked !== docked) drawer.close();
    discardDetail();
    const record = {
      job, docked, scope: new AbortController(), opener: opener.dataset.focusKey,
      openerDialog: opener.closest('dialog'), openerList: opener.closest('.record-list'), activeTab: 'summary'
    };
    detail = record;
    updateSelectedRow(job.job_id);
    renderDetailHeader(record);
    updateTabs(record);
    selectTab(record, tab);
    if (!drawer.open) {
      if (docked) {
        by('job-box').append(drawer);
        drawer.show();
      } else {
        document.body.append(drawer);
        drawer.showModal();
      }
    }
    try {
      const loaded = await api(jobPath(job.job_id), {signal: record.scope.signal});
      if (detail !== record) return;
      updateDetail(record, loaded, true);
      if (record.activeTab === 'summary' && tab !== 'summary' && !by('tab-' + tab).hidden) selectTab(record, tab);
      if (!jobActive(record.job) && !knownStreams.has(job.job_id)) void checkReplay(record);
    } catch (error) {
      if (detail === record) report(error, by('detail-error'), '找不到该任务。');
    }
  }
  function discardDetail() {
    if (!detail) return;
    detail.scope.abort();
    detail.liveController?.abort();
    detail.imageController?.abort();
    clearImage(detail);
    detail = undefined;
    resetCopy(by('copy-id'));
    by('id-feedback').textContent = '';
    by('detail-error').textContent = '';
    by('auto-scroll').checked = true;
    by('live-output').replaceChildren();
    by('live-note').textContent = '';
    by('stop-live').hidden = false;
    by('restart-live').hidden = true;
    by('job-details').replaceChildren();
    by('panel-log').replaceChildren();
    by('panel-diff').replaceChildren();
    by('image-picker').replaceChildren();
  }
  function closeDrawer() {
    if (!detail) return;
    const opener = detail?.opener;
    const parent = detail?.openerDialog;
    const list = detail?.openerList;
    const id = detail?.job.job_id;
    drawer.close();
    discardDetail();
    if (parent?.open) {
      (findFocus(list || parent, opener) || parent.querySelector('[data-close-panel]'))?.focus({preventScroll: true});
      return;
    }
    if (!by('devices-section').hidden) {
      (findFocus(by('nodes'), opener) || by('nodes-title')).focus({preventScroll: true});
      return;
    }
    const original = findFocus(by('jobs'), opener);
    (original && !original.disabled ? original : findFocus(by('jobs'), 'row:' + id) || by('jobs-title')).focus({preventScroll: true});
  }
  function renderDetailHeader(record) {
    const {job} = record;
    by('detail-title').textContent = jobTitle(job);
    by('detail-id').textContent = shortID(job.job_id);
    by('detail-id').title = job.job_id;
    by('detail-node').textContent = nodeName(job.node_id);
    by('detail-state').replaceChildren(jobBadge(job));
    const cancel = by('detail-cancel');
    cancel.hidden = !jobActive(job);
    cancel.disabled = cannotCancel(job);
    cancel.textContent = job.status === 'cancelling' ? '正在取消…' : '取消任务';
  }
  function updateDetail(record, next, force = false) {
    const current = record.job;
    if (current.updated_at && next.updated_at && Date.parse(next.updated_at) < Date.parse(current.updated_at)) return;
    if (!force && JSON.stringify(current) === JSON.stringify(next)) return;
    record.job = next;
    renderDetailHeader(record);
    updateTabs(record);
    selectTab(record, record.activeTab, false);
  }
  function updateTabs(record) {
    const {job} = record;
    by('tab-live').hidden = !(jobActive(job) || record.liveStarted || knownStreams.has(job.job_id));
    by('tab-log').hidden = !job.artifact_id;
    by('tab-diff').hidden = !(job.diff_artifact_id || job.diff_patch);
    by('tab-images').hidden = !imageIDs(job).length;
  }
  function selectTab(record, name, resetScroll = true) {
    if (by('tab-' + name).hidden) name = 'summary';
    record.activeTab = name;
    for (const tab of tabs) {
      const selected = tab.id === 'tab-' + name;
      tab.setAttribute('aria-selected', selected);
      tab.tabIndex = selected ? 0 : -1;
      by(tab.getAttribute('aria-controls')).hidden = !selected;
    }
    if (resetScroll) by('drawer-content').scrollTop = 0;
    if (name === 'summary') renderSummary(record.job);
    if (name === 'live') {
      if (!record.liveStarted) void startLive(record);
      else if (by('auto-scroll').checked) scrollLive();
    }
    if (name === 'log' && record.logID !== record.job.artifact_id) {
      record.logID = record.job.artifact_id;
      mountArtifactReader(by('panel-log'), record, record.logID);
    }
    if (name === 'diff') renderDiff(record);
    if (name === 'images') renderImages(record);
  }
  function renderSummary(job) {
    const summary = by('job-details');
    const fields = make('dl');
    const active = jobActive(job);
    const kind = jobFailureKind(job);
    const resultText = kind === 'transport' ? '未收到结果' :
      kind === 'exit_code' ? '非 0 退出（退出码 ' + job.exit_code + '）' : jobStatusLabel(job);
    const exitText = active ? undefined : (job.exit_code >= 0 ? job.exit_code : undefined);
    for (const [label, value] of [
      ['设备', nodeName(job.node_id)], ['类型', kindName(job.request?.kind)],
      ['传输回执', deliverySummaryText(job)], ['执行结果', resultText],
      ['退出码', exitText], ['耗时', active ? '—' : duration(job.duration_ms)],
      ['日志节省', size(job.saved_bytes)], ['同步分支', job.sync?.branch || job.sync?.source_branch],
      ['提交版本', job.sync?.head]
    ]) {
      if (value !== undefined && value !== '') fields.append(make('dt', label), make('dd', value));
    }
    summary.replaceChildren(fields);
    const notes = {
      transport: 'Banyan 通道或节点连接中断，未收到任务回执，请先检查桥接中继与设备在线状态。',
      timeout: '任务已送达并正常回传，但远端执行超出时限被终止。',
      exec_error: '任务已送达并收到回执，但远端环境或启动前检查未通过。',
      exit_code: '任务已送达并回传结果，目标进程返回非 0 退出码。'
    };
    if (notes[kind]) summary.append(make('p', notes[kind], 'panel-note muted'));
    if (job.recovery_hint) summary.append(make('p', '建议：' + job.recovery_hint, 'panel-note'));
    function list(title, values, tag = 'ul', className) {
      if (!values?.length) return;
      const entries = make(tag, undefined, className);
      for (const value of values) entries.append(make('li', value));
      summary.append(make('h3', title), entries);
    }
    if (job.summary) summary.append(make('h3', '执行结果'), make('pre', job.summary));
    list('执行步骤', job.steps?.map(step => {
      const normalized = step.status === 'failed' && !step.failure_kind && !(Number(step.exit_code) > 0)
        ? {...step, failure_kind: 'exec_error'} : step;
      const stepLabel = jobStatusLabel(normalized);
      const exitSuffix = step.exit_code != null && step.exit_code >= 0 && !stepLabel.includes('退出码')
        ? ' · 退出码 ' + step.exit_code : '';
      return step.name + ' · ' + stepLabel + exitSuffix;
    }), 'ol');
    list('错误摘要', job.error_highlights, 'ul', kind === 'transport' ? 'error-list' : 'warn-list');
    list('变更文件', job.changed_files);
  }
  function renderDiff(record) {
    const job = record.job;
    const previous = record.diffSource;
    if (previous && job.diff_patch === previous.diff_patch && job.diff_patch_encoding === previous.diff_patch_encoding &&
        job.diff_artifact_id === previous.diff_artifact_id) return;
    record.diffSource = job;
    const panel = by('panel-diff');
    panel.replaceChildren();
    let patch = job.diff_patch;
    if (patch && job.diff_patch_encoding === 'base64') {
      try {
        patch = new TextDecoder().decode(Uint8Array.from(atob(patch), char => char.charCodeAt(0)));
      } catch {
        panel.append(make('p', '无法解码变更内容。', 'notice'));
        patch = undefined;
      }
    }
    if (!patch) {
      if (job.diff_artifact_id) {
        const artifact = make('div');
        panel.append(artifact);
        mountArtifactReader(artifact, record, job.diff_artifact_id);
      }
      return;
    }
    const output = make('pre', undefined, 'diff-output');
    output.tabIndex = 0;
    output.setAttribute('aria-label', '变更 Diff');
    const lines = patch.split('\n');
    output.replaceChildren(...lines.map((line, index) => {
      let tone;
      if (line.startsWith('@@')) tone = 'diff-hunk';
      else if (line.startsWith('+') && !line.startsWith('+++')) tone = 'diff-add';
      else if (line.startsWith('-') && !line.startsWith('---')) tone = 'diff-remove';
      return make('span', line + (index < lines.length - 1 ? '\n' : ''), tone);
    }));
    if (job.diff_artifact_id) {
      const artifact = make('div');
      artifact.hidden = true;
      let mounted = false;
      const toggle = button('查看工件', () => {
        artifact.hidden = !artifact.hidden;
        output.hidden = !artifact.hidden;
        toggle.textContent = artifact.hidden ? '查看工件' : '查看内联变更';
        if (!artifact.hidden && !mounted) {
          mounted = true;
          mountArtifactReader(artifact, record, job.diff_artifact_id);
        }
      });
      panel.append(toggle, artifact);
    }
    panel.append(output);
  }

  async function checkReplay(record) {
    let reader;
    try {
      const response = await request(jobPath(record.job.job_id) + '/stream', {signal: record.scope.signal});
      reader = response.body.getReader();
      await readEvents(reader, event => {
        if (detail !== record || event === 'done') return false;
        if (event === 'log') {
          knownStreams.add(record.job.job_id);
          updateTabs(record);
          return false;
        }
        return true;
      });
    } catch (error) {
      if (detail === record && error.status === 401) report(error);
    } finally {
      if (reader) await reader.cancel().catch(() => {});
    }
  }
  function scrollLive() {
    const output = by('live-output');
    output.scrollTop = output.scrollHeight;
  }
  function liveControls(running, restart = false) {
    by('stop-live').hidden = !running;
    by('restart-live').hidden = !restart;
  }
  function stopLive(record) {
    record.liveController?.abort();
    record.liveController = undefined;
    liveControls(false, true);
    by('live-note').textContent = '已停止实时输出。';
    by('restart-live').focus();
  }
  async function startLive(record) {
    record.liveController?.abort();
    const controller = new AbortController();
    record.liveController = controller;
    record.liveStarted = true;
    const id = record.job.job_id;
    const output = by('live-output');
    const note = by('live-note');
    const isCurrent = () => detail === record && record.liveController === controller;
    const maxTail = 256 * 1024;
    output.replaceChildren('');
    const tail = output.firstChild;
    liveControls(true);
    note.textContent = '正在连接实时输出…';
    let reader;
    let finished = false;
    try {
      const response = await request(jobPath(id) + '/stream', {
        signal: AbortSignal.any([record.scope.signal, controller.signal]), stream: true
      });
      reader = response.body.getReader();
      await readEvents(reader, (event, data) => {
        if (!isCurrent()) return false;
        const payload = JSON.parse(data);
        if (event === 'log') {
          knownStreams.add(id);
          note.textContent = '正在接收实时输出';
          tail.appendData(payload.chunk);
          if (tail.length > maxTail) tail.deleteData(0, tail.length - maxTail);
          if (record.activeTab === 'live' && by('auto-scroll').checked) scrollLive();
        } else if (event === 'status' || event === 'done') {
          finished = event === 'done';
          if (!finished && jobActive(payload)) knownStreams.add(id);
          note.textContent = (finished ? '实时输出已结束 · ' : '任务状态 · ') + jobStatusLabel(payload);
          if (payload.job_id === id) {
            jobs = jobs.map(job => job.job_id === id ? payload : job);
            if (status) renderStatus();
            renderJobs();
            updateDetail(record, payload);
          }
          if (finished) {
            stopPoll();
            void refresh(true);
          }
        }
        return !finished;
      });
      if (isCurrent() && !finished) note.textContent = '实时输出连接中断。';
    } catch (error) {
      if (isCurrent()) report(error, note, '找不到该任务。');
    } finally {
      if (reader) await reader.cancel().catch(() => {});
      if (isCurrent()) {
        record.liveController = undefined;
        if (document.activeElement === by('stop-live')) output.focus();
        liveControls(false, !finished);
      }
    }
  }

  function mountArtifactReader(panel, record, id) {
    const form = make('form', undefined, 'log-controls');
    function field(label, name, type, value) {
      const wrapper = make('label', label, 'field');
      const input = make('input');
      Object.assign(input, {name, type, value});
      wrapper.append(input);
      form.append(wrapper);
      return input;
    }
    const grep = field('搜索日志', 'grep', 'text', '');
    grep.placeholder = '关键词或正则';
    grep.maxLength = 4096;
    const offset = field('起始行', 'offset', 'number', '1');
    const limit = field('行数', 'limit', 'number', '80');
    for (const field of [offset, limit]) {
      field.min = '1';
      field.required = true;
    }
    limit.max = '200';
    const submit = make('button', '读取', 'primary');
    submit.type = 'submit';
    form.append(submit);

    const toolbar = make('div', undefined, 'actions');
    const previous = button('上一页', () => navigate(-1));
    const next = button('下一页', () => navigate(1));
    const output = make('pre');
    output.tabIndex = 0;
    output.setAttribute('aria-label', '日志内容');
    const note = make('p', undefined, 'panel-note muted');
    note.setAttribute('role', 'status');
    const copyStatus = make('span', undefined, 'muted');
    copyStatus.setAttribute('role', 'status');
    const copy = button('', () => void copyText(copy, pageText, copyStatus), 'quiet');
    copy.append(icon('copy'), make('span', '复制当前页'));
    previous.disabled = next.disabled = copy.disabled = true;
    toolbar.append(previous, next, copy, copyStatus);
    panel.replaceChildren(form, toolbar, output, note);
    let pageText = '';
    let page;
    let loading = false;
    let readController;
    const isMounted = () => detail === record && form.isConnected;

    function navigate(direction) {
      if (!page || loading) return;
      offset.value = String(Math.max(1, page.from + direction * page.count));
      limit.value = String(page.count);
      grep.value = page.grep;
      void read();
    }
    async function read() {
      if (!isMounted()) return;
      if (!form.reportValidity()) return;
      readController?.abort();
      const controller = new AbortController();
      readController = controller;
      const isCurrent = () => isMounted() && readController === controller;
      const formData = new FormData(form);
      const from = Number(formData.get('offset'));
      const count = Number(formData.get('limit'));
      loading = true;
      previous.disabled = next.disabled = copy.disabled = true;
      resetCopy(copy);
      copyStatus.textContent = '';
      note.textContent = '正在读取…';
      output.replaceChildren();
      try {
        const result = await api(artifactPath(record.job.node_id, id) + '?' + new URLSearchParams(formData), {
          signal: AbortSignal.any([record.scope.signal, controller.signal])
        });
        if (!isCurrent()) return;
        const lines = result.lines || [];
        const total = Number(result.total_lines) || 0;
        page = {from, count, grep: formData.get('grep')};
        pageText = lines.join('\n');
        output.textContent = lines.length ? pageText : '这里没有匹配的日志。';
        output.scrollTop = 0;
        note.textContent = (from <= total ? '第 ' + from + '–' + Math.min(from + count - 1, total) + ' 行 · ' : '') +
          '共 ' + total + ' 行' + (result.truncated ? ' · 日志已截断' : '');
        previous.disabled = from <= 1;
        next.disabled = from + count > total;
        copy.disabled = !lines.length;
      } catch (error) {
        if (isCurrent()) report(error, note, '找不到这份日志。');
      } finally {
        if (isCurrent()) loading = false;
      }
    }
    form.addEventListener('submit', event => {
      event.preventDefault();
      void read();
    });
    void read();
  }

  function clearImage(record) {
    const preview = by('image-preview');
    const download = by('image-download');
    preview.hidden = download.hidden = true;
    preview.removeAttribute('src');
    download.removeAttribute('href');
    if (record.imageURL) URL.revokeObjectURL(record.imageURL);
    record.imageURL = undefined;
  }
  function renderImages(record) {
    const images = imageIDs(record.job);
    const key = JSON.stringify(images);
    if (record.imageSet === key) return;
    record.imageSet = key;
    const picker = by('image-picker');
    const selected = picker.value;
    picker.replaceChildren(...images.map((id, index) => {
      const option = make('option', '截图 ' + (index + 1));
      option.value = id;
      return option;
    }));
    by('image-field').hidden = images.length < 2;
    if (images.includes(selected)) picker.value = selected;
    if (picker.value) void readImage(record, picker.value);
  }
  async function readImage(record, id) {
    record.imageController?.abort();
    const controller = new AbortController();
    record.imageController = controller;
    const isCurrent = () => detail === record && record.imageController === controller;
    clearImage(record);
    const note = by('image-note');
    note.textContent = '正在加载截图…';
    try {
      const response = await request(artifactPath(record.job.node_id, id) + '/raw', {
        signal: AbortSignal.any([record.scope.signal, controller.signal])
      });
      const blob = await response.blob();
      if (!isCurrent()) return;
      record.imageURL = URL.createObjectURL(blob);
      const preview = by('image-preview');
      const download = by('image-download');
      const isImage = blob.type.startsWith('image/');
      if (isImage) {
        preview.src = record.imageURL;
        preview.hidden = false;
      }
      const extension = isImage ? blob.type.slice(6) : 'bin';
      download.download = id + '.' + (extension === 'jpeg' ? 'jpg' : extension);
      download.href = record.imageURL;
      download.hidden = false;
      note.textContent = (isImage ? '' : '当前格式无法预览，可下载查看。 · ') + size(blob.size);
    } catch (error) {
      if (isCurrent()) report(error, note, '找不到这张截图。');
    }
  }

  function jobLink(id, key, nodeID) {
    return recordLink('任务 ' + id, key, 'drawer', event => {
      const job = dashboardJobs().find(entry => entry.job_id === id) || {job_id: id, node_id: nodeID};
      void openJob(job, jobActive(job) ? 'live' : jobFailed(job) ? 'log' : 'summary', event.currentTarget);
    });
  }

