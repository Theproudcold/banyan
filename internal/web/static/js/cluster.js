  const watchdogPath = '/api/watchdog';
  const anomalyNames = new Map([
    ['stalled', '卡死'], ['dispatch_timeout', '派发超时'], ['error_loop', '循环报错'], ['node_offline', '节点掉线']
  ]);
  const watchdogActions = new Map([['alert', '仅告警'], ['cancel', '取消任务'], ['retry', '重试任务']]);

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
    const count = alerts.filter(alert => !alert.acknowledged && !alert.resolved_at).length;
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
    const alertRank = alert => alert.resolved_at ? 2 : alert.acknowledged ? 1 : 0;
    const orderedAlerts = alerts.slice().sort((a, b) => alertRank(a) - alertRank(b));
    renderPanelList(by('watchdog-alerts'), orderedAlerts, alert => watchdogAlertRow(alert, cancellable.has(alert.job_id)), '暂无告警。');
  }
  function watchdogAlertRow(alert, canCancel) {
    const id = alert.alert_id;
    const resolved = Boolean(alert.resolved_at);
    const row = make('article', undefined, 'panel-record' + (resolved || alert.acknowledged ? '' : ' attention'));
    const labels = make('div', undefined, 'labels');
    labels.append(badge(anomalyNames.get(alert.kind) || alert.kind, resolved ? '' : 'warn'),
      badge(resolved ? '已恢复' : alert.acknowledged ? '已确认' : '未确认', resolved ? 'ok' : alert.acknowledged ? '' : 'warn'));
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
    if (!resolved && !alert.acknowledged) add('确认告警', '');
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
