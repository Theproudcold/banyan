  let threadRef;
  const watchdogPath = '/api/watchdog';
  const routerPath = '/api/router';
  const triggerPath = '/api/triggers';
  const anomalyNames = new Map([
    ['stalled', '卡死'], ['dispatch_timeout', '派发超时'], ['error_loop', '循环报错'], ['node_offline', '节点掉线']
  ]);
  const watchdogActions = new Map([['alert', '仅告警'], ['cancel', '取消任务'], ['retry', '重试任务']]);
  const threadStates = new Map([['active', '活跃'], ['paused', '已暂停'], ['closed', '已关闭']]);
  const triggerDecisions = new Map([
    ['dispatched', '已派发'], ['direct_routed', '直连路由'], ['workflow_started', '已启动工作流'],
    ['dropped_fast', '快速过滤'], ['dropped_slow', '深度过滤'], ['deduped', '已去重'],
    ['paused', '已暂停'], ['error', '路由失败']
  ]);
  function loadWatchdog(onlyIdle = false) {
    return readPanel('watchdog', signal => api(watchdogPath, {signal}), renderWatchdog, by('watchdog-error'), onlyIdle);
  }
  function renderWatchdog(snapshot) {
    activeHealth = (snapshot.active_jobs || []).map(job => ({...job, request: {kind: job.kind}}));
    if (status) {
      renderStatus();
      renderJobs();
    }
    const alerts = snapshot.alerts || [];
    const count = alerts.filter(alert => !alert.acknowledged).length;
    const counter = by('watchdog-count');
    if (counter.firstChild?.nodeValue !== String(count)) {
      counter.replaceChildren(String(count), make('span', ' 条未确认告警', 'visually-hidden'));
    }
    counter.hidden = !count;
    counter.classList.toggle('warn', count > 0);
    by('open-watchdog').classList.toggle('attention', count > 0);
    if (!watchdogDrawer.open) return;
    by('watchdog-status').replaceChildren(
      badge(snapshot.enabled ? '已启用' : '已停用', snapshot.enabled ? 'ok' : ''),
      metaLine('自动动作：' + (watchdogActions.get(snapshot.action) || snapshot.action), '扫描 ' + snapshot.scan_count + ' 次',
        snapshot.last_scan_at ? '最近扫描 ' + localTime(snapshot.last_scan_at) : '尚未扫描')
    );
    const cancellable = new Set((snapshot.active_jobs || []).filter(job => job.status !== 'cancelling').map(job => job.job_id));
    renderPanelList(by('watchdog-jobs'), snapshot.active_jobs, health => {
      const row = make('article', undefined, 'panel-record');
      const labels = make('div', undefined, 'labels');
      const anomalies = health.anomalies || [];
      labels.append(jobBadge(health), ...anomalies.map(kind => badge(anomalyNames.get(kind) || kind, 'warn')));
      if (!anomalies.length) labels.append(badge('正常', 'ok'));
      row.append(labels, jobLink(health.job_id, 'health:' + health.job_id, health.node_id),
        metaLine('设备 ' + nodeLabel(health.node_id), health.node_online ? '在线' : '离线',
          health.agent || kindName(health.kind), '空闲 ' + health.idle_sec + ' 秒', '输出 ' + size(health.output_bytes)));
      return row;
    }, '当前没有活跃任务。');
    const orderedAlerts = alerts.slice().sort((a, b) => Number(a.acknowledged) - Number(b.acknowledged));
    renderPanelList(by('watchdog-alerts'), orderedAlerts, alert => watchdogAlertRow(alert, cancellable.has(alert.job_id)), '暂无告警。');
  }
  function watchdogAlertRow(alert, canCancel) {
    const id = alert.alert_id;
    const row = make('article', undefined, 'panel-record' + (alert.acknowledged ? '' : ' attention'));
    const labels = make('div', undefined, 'labels');
    labels.append(badge(anomalyNames.get(alert.kind) || alert.kind, 'warn'),
      badge(alert.acknowledged ? '已确认' : '未确认', alert.acknowledged ? '' : 'warn'));
    row.append(labels, jobLink(alert.job_id, 'alert-job:' + id, alert.node_id),
      metaLine('设备 ' + nodeLabel(alert.node_id), 'Agent ' + (alert.agent || '—'), localTime(alert.updated_at)),
      make('p', alert.detail, 'panel-note'),
      metaLine('已采取动作：' + (watchdogActions.get(alert.action_taken) || alert.action_taken)));
    if (alert.sample_line) {
      const sample = make('pre', alert.sample_line);
      sample.setAttribute('aria-label', '重复报错样本');
      row.append(sample);
    }
    if (alert.replacement_job_id) {
      row.append(metaLine('重试任务'), jobLink(alert.replacement_job_id, 'replacement:' + id));
    }
    const actions = make('div', undefined, 'actions');
    const add = (label, action, tone) => actions.append(panelAction(watchdogDrawer, label, id + ':' + action,
      () => void acknowledgeAlert(id, action), tone));
    if (!alert.acknowledged) add('确认告警', '');
    if (canCancel) add('取消任务', 'cancel', 'danger');
    if (!alert.replacement_job_id) add('重试任务', 'retry');
    if (actions.childElementCount) row.append(actions);
    return row;
  }
  function acknowledgeAlert(id, action) {
    return runPanelAction(watchdogDrawer, by('watchdog-error'), async signal => {
      await api(watchdogPath + '/alerts/' + encodeURIComponent(id) + '/ack', {...postJSON({action}), signal, timeout: 120_000});
      if (signal.aborted) return;
      await loadWatchdog();
      if (!signal.aborted && action) void refresh(true);
    });
  }
  function scanWatchdog() {
    return runPanelAction(watchdogDrawer, by('watchdog-error'), async signal => {
      const snapshot = await api(watchdogPath + '/scan', {method: 'POST', hubError: true, signal, timeout: 120_000});
      if (signal.aborted) return;
      stopPanelRead('watchdog');
      renderWatchdog(snapshot);
      void refresh(true);
    });
  }

  function refreshRouter() {
    if (!routerDrawer.open) return;
    void readPanel('router', signal => Promise.all([
      api(routerPath, {signal}), api(routerPath + '/threads', {signal}), api(triggerPath, {signal})
    ]), renderRouter, by('router-error'));
    if (threadRef) void loadRouterThread();
  }
  function renderRouter([snapshot, threads, triggers]) {
    const stats = snapshot.stats;
    by('router-status').replaceChildren(
      badge(snapshot.enabled ? '路由已启用' : '路由已停用', snapshot.enabled ? 'ok' : ''),
      metaLine(snapshot.rule_count + ' 条规则', snapshot.schedule_count + ' 个定时任务',
        snapshot.active_threads + ' / ' + snapshot.total_threads + ' 个活跃线程'),
      metaLine('派发 ' + stats.dispatched, '过滤 ' + (stats.dropped_fast + stats.dropped_slow),
        '去重 ' + stats.deduped, '直连路由 ' + stats.direct_routed, '工作流 ' + stats.workflow_started)
    );
    const sources = new Map();
    for (const {event} of triggers || []) {
      if (!sources.has(event.thread_ref)) sources.set(event.thread_ref, event.source);
    }
    renderPanelList(by('router-threads'), threads,
      thread => routerThreadRow(thread, sources.get(thread.thread_ref)), '暂无线程。');
    renderPanelList(by('router-triggers'), triggers, triggerRow, '暂无触发历史。');
  }
  function selectRouterView(history) {
    by('show-threads').setAttribute('aria-pressed', !history);
    by('show-triggers').setAttribute('aria-pressed', history);
    by('router-threads').hidden = history;
    by('router-triggers').hidden = !history;
    if (history) closeRouterThread();
  }
  function routerThreadRow(thread, source) {
    const ref = thread.thread_ref;
    const row = make('article', undefined, 'panel-record');
    const link = recordLink(ref, 'thread:' + ref, 'router-thread', () => openRouterThread(ref));
    link.setAttribute('aria-expanded', threadRef === ref);
    row.append(link, badge(threadStates.get(thread.status) || thread.status, thread.status === 'active' ? 'ok' : ''),
      metaLine('来源 ' + (source || '—'), '规则 ' + (thread.rule || '—'), thread.repo),
      metaLine('会话 ' + (thread.session_id || '—'), '设备 ' + nodeLabel(thread.node_id)));
    const controls = make('div', undefined, 'actions');
    const add = (label, status, tone) => controls.append(panelAction(routerDrawer, label, ref + ':' + status,
      () => void setThreadStatus(ref, status), tone));
    if (thread.status === 'active') add('暂停', 'paused');
    else add('恢复', 'active');
    if (thread.status !== 'closed') add('关闭', 'closed', 'danger');
    row.append(controls);
    return row;
  }
  function openRouterThread(ref) {
    threadRef = ref;
    for (const control of by('router-threads').querySelectorAll('[aria-expanded]')) {
      control.setAttribute('aria-expanded', control.dataset.focusKey === 'thread:' + ref);
    }
    by('router-thread').hidden = false;
    by('router-thread-title').textContent = '线程触发历史 · ' + ref;
    by('router-thread-error').textContent = '';
    by('router-thread-triggers').replaceChildren(make('p', '正在加载线程…', 'empty'));
    by('close-router-thread').focus({preventScroll: true});
    by('router-thread').scrollIntoView({block: 'nearest'});
    void loadRouterThread();
  }
  function closeRouterThread(restoreFocus = false) {
    const key = threadRef && 'thread:' + threadRef;
    const opener = findFocus(by('router-threads'), key);
    opener?.setAttribute('aria-expanded', 'false');
    threadRef = undefined;
    stopPanelRead('router-thread');
    by('router-thread').hidden = true;
    if (restoreFocus) (opener || by('show-threads')).focus({preventScroll: true});
  }
  function loadRouterThread() {
    const query = new URLSearchParams({ref: threadRef});
    return readPanel('router-thread', signal => api(routerPath + '/thread?' + query, {signal}), detail => {
      renderPanelList(by('router-thread-triggers'), detail.triggers, triggerRow, '该线程暂无触发记录。');
    }, by('router-thread-error'));
  }
  function setThreadStatus(ref, status) {
    return runPanelAction(routerDrawer, by('router-error'), async signal => {
      await api(routerPath + '/thread/state', {...postJSON({thread_ref: ref, status}), signal});
      if (!signal.aborted) refreshRouter();
    });
  }
  function triggerRow(record) {
    const row = make('article', undefined, 'panel-record');
    const tone = record.decision === 'error' ? 'bad' : record.job_id || record.workflow_id ? 'ok' : '';
    const heading = make('div', undefined, 'labels');
    heading.append(badge(triggerDecisions.get(record.decision) || record.decision, tone));
    if (record.event.subject) heading.append(make('strong', record.event.subject));
    row.append(heading, metaLine(record.event.source, record.event.event_type, '仓库 ' + (record.event.repo || record.event.repo_path || '—'),
      localTime(record.processed_at || record.received_at)));
    if (record.reason) row.append(make('p', record.reason, 'panel-note'));
    const links = make('div', undefined, 'actions');
    if (record.job_id) links.append(jobLink(record.job_id, 'trigger-job:' + record.trigger_id, record.node_id));
    if (record.workflow_id) links.append(recordLink('工作流 ' + record.workflow_id, 'trigger-workflow:' + record.trigger_id, 'workflow-drawer',
      event => openWorkflow(record.workflow_id, event.currentTarget)));
    if (links.childElementCount) row.append(links);
    return row;
  }
  function sendTestTrigger(form) {
    const fields = new FormData(form);
    const input = {
      source: fields.get('source').trim(), event_type: fields.get('event_type').trim(),
      repo: fields.get('repo').trim(), thread_ref: fields.get('thread_ref').trim(),
      subject: fields.get('title').trim(), body: fields.get('body')
    };
    return runPanelAction(routerDrawer, by('trigger-error'), async signal => {
      const result = by('trigger-result');
      result.replaceChildren();
      result.hidden = true;
      try {
        const record = await api(triggerPath, {...postJSON(input), signal, timeout: 120_000});
        if (!signal.aborted) {
          result.replaceChildren(triggerRow(record));
          result.hidden = false;
        }
      } catch (error) {
        if (!signal.aborted && error.payload?.decision) {
          result.replaceChildren(triggerRow(error.payload));
          result.hidden = false;
        }
        throw error;
      } finally {
        if (!signal.aborted) refreshRouter();
      }
    });
  }

