  'use strict';
  const by = id => document.getElementById(id);
  const make = (tag, text, className) => {
    const element = document.createElement(tag);
    if (text !== undefined) element.textContent = text;
    if (className) element.className = className;
    return element;
  };
  function icon(name) {
    const ns = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(ns, 'svg');
    const use = document.createElementNS(ns, 'use');
    svg.setAttribute('class', 'icon');
    svg.setAttribute('aria-hidden', 'true');
    use.setAttribute('href', '#i-' + name);
    svg.append(use);
    return svg;
  }
  function button(text, handler, className) {
    const control = make('button', text, className);
    control.type = 'button';
    control.addEventListener('click', handler);
    return control;
  }

  const storeKey = 'banyan-token';
  const initialURL = new URL(location.href);
  let initialToken = initialURL.searchParams.get('token') || '';
  if (initialURL.searchParams.has('token')) {
    initialURL.searchParams.delete('token');
    history.replaceState(null, '', initialURL.pathname + initialURL.search + initialURL.hash);
  }
  try { initialToken ||= sessionStorage.getItem(storeKey) || ''; } catch {}

  const drawer = by('drawer');
  const connectModal = by('connect-modal');
  const sshHostModal = by('ssh-host-modal');
  const sshSettingsModal = by('ssh-settings-modal');
  const sshRemoveModal = by('ssh-remove-modal');
  const sshLogModal = by('ssh-log-modal');
  const sshDialogs = [sshHostModal, sshSettingsModal, sshRemoveModal, sshLogModal];
  const watchdogDrawer = by('watchdog-drawer');
  const workflowDrawer = by('workflow-drawer');
  const routerDrawer = by('router-drawer');
  const tokenModal = by('token-modal');
  const monitorDialogs = [watchdogDrawer, workflowDrawer, routerDrawer, tokenModal];
  const dashboardEvents = new Set(['ready', 'node.capabilities_changed', 'node.online', 'node.offline', 'job.updated']);
  const copyTimers = new WeakMap();
  const panelReads = new Map();
  const panelActions = new WeakMap();
  const monitorRefreshes = new Set();
  let dashboardRefreshPending = false;
  let session = new AbortController();
  let token = '';
  let status;
  let poll;
  let eventRefreshTimer;
  let refreshQueued = false;
  let pausePending = false;
  let unlocking = false;

  function saveToken(value) {
    try {
      if (value) sessionStorage.setItem(storeKey, value);
      else sessionStorage.removeItem(storeKey);
    } catch {}
  }
  function passwordVisible(visible) {
    by('token').type = visible ? 'text' : 'password';
    const toggle = by('show-token');
    const label = visible ? '隐藏密钥' : '显示密钥';
    toggle.setAttribute('aria-label', label);
    toggle.title = label;
    toggle.querySelector('use').setAttribute('href', visible ? '#i-eye-off' : '#i-eye');
  }
  function lock(message = '') {
    session.abort();
    clearTimeout(eventRefreshTimer);
    eventRefreshTimer = undefined;
    dashboardRefreshPending = false;
    monitorRefreshes.clear();
    session = new AbortController();
    token = '';
    saveToken('');
    discardDetail();
    drawer.close();
    connectModal.close();
    for (const dialog of sshDialogs) closeSSHDialog(dialog, true);
    resetMonitorPanels();
    sshHosts = [];
    sshSettings = {};
    sshPending.clear();
    by('snippet').replaceChildren();
    status = undefined;
    resetWorkspace();
    jobs = [];
    totalJobs = 0;
    poll = undefined;
    refreshQueued = pausePending = unlocking = false;
    pendingCancels.clear();
    refreshingNodes.clear();
    knownStreams.clear();
    lastJobID = undefined;
    statusFilter = 'all';
    by('job-search').value = '';
    by('job-node-filter').value = '';
    updateFilters();
    by('nodes').replaceChildren();
    by('jobs').replaceChildren();
    by('refresh').removeAttribute('aria-busy');
    by('workbench').hidden = true;
    by('error').textContent = '';
    by('gate').hidden = false;
    by('gate-error').textContent = message;
    by('token').value = '';
    passwordVisible(false);
    unlockBusy(false);
    by('token').focus();
  }
  function unlockBusy(busy) {
    unlocking = busy;
    by('unlock-button').disabled = busy;
    by('unlock-button').textContent = busy ? '正在连接…' : '连接';
    by('token').readOnly = busy;
  }
  async function request(path, options = {}) {
    const {signal, stream, hubError, timeout = 35_000, ...settings} = options;
    const signals = [session.signal];
    if (signal) signals.push(signal);
    if (!stream) signals.push(AbortSignal.timeout(timeout));
    const response = await fetch(path, {
      ...settings, cache: 'no-store', redirect: 'error', signal: AbortSignal.any(signals),
      headers: {Authorization: 'Bearer ' + token, ...(settings.body ? {'Content-Type': 'application/json'} : {})}
    });
    if (!response.ok) {
      const failure = new Error('HTTP ' + response.status);
      failure.status = response.status;
      if (hubError) {
        failure.payload = await response.json().catch(() => null);
        failure.detail = failure.payload?.error;
      }
      throw failure;
    }
    return response;
  }
  async function api(path, options) {
    return (await request(path, options)).json();
  }
  function errorText(error, missing = '找不到所选内容。', unavailable = '设备暂时不可用，请稍后重试。') {
    return ({
      401: '访问密钥无效或已失效，请重新输入。',
      400: '请求参数有误，请检查后重试。',
      404: missing,
      429: '尝试次数过多，请稍后重试。',
      502: '设备未能返回数据，请检查设备状态后重试。',
      503: unavailable
    })[error.status] || (error.status ? '主机处理失败（HTTP ' + error.status + '）。' : '无法连接 Banyan 主机，请检查网络后重试。');
  }
  function report(error, target = by('error'), missing, unavailable) {
    const message = errorText(error, missing, unavailable);
    if (error.status === 401) lock(message);
    else target.textContent = message;
  }
  function connection(connected) {
    const label = connected ? '已连接' : '连接中断';
    if (by('connection-state').textContent !== label) by('connection-state').textContent = label;
    by('connection').classList.toggle('ok', connected);
    by('connection').classList.toggle('bad', !connected);
    by('connection').querySelector('.dot').classList.toggle('pulse', connected);
  }
  async function unlock(key) {
    if (!key || unlocking) return;
    const scope = session;
    token = key;
    unlockBusy(true);
    by('gate-error').textContent = '';
    try {
      const snapshot = await loadDashboard(scope.signal, true);
      if (scope.signal.aborted) return;
      saveToken(token);
      renderDashboard(snapshot);
      connection(true);
      by('token').value = '';
      passwordVisible(false);
      by('gate').hidden = true;
      by('workbench').hidden = false;
      by('workbench-title').focus();
      void loadWatchdog(true);
      void watchDashboard(scope.signal);
    } catch (error) {
      if (scope.signal.aborted) return;
      if (error.status === 401) lock(errorText(error));
      else {
        token = '';
        by('gate-error').textContent = errorText(error, '找不到 Banyan 主机。', '主机暂时无法连接，请稍后重试。');
      }
    } finally {
      if (!scope.signal.aborted) unlockBusy(false);
    }
  }
  async function loadDashboard(signal, verifyKey = false) {
    const statusRequest = api('/api/status', {signal});
    if (verifyKey) await statusRequest;
    const sshRequest = api(sshPath, {signal}).catch(error => {
      if (error.status === 404) return null;
      throw error;
    });
    const [nextStatus, response, nextSSH] = await Promise.all([statusRequest, request('/api/jobs?limit=50', {signal}), sshRequest]);
    const nextJobs = (await response.json()) || [];
    return {nextStatus, nextJobs, nextSSH, total: response.headers.get('X-Total-Count') ?? nextJobs.length};
  }
  function renderDashboard({nextStatus, nextJobs, nextSSH, total}) {
    status = nextStatus;
    sshHosts = nextSSH?.hosts || [];
    sshSettings = nextSSH?.settings || {};
    jobs = nextJobs;
    totalJobs = total;
    renderStatus();
    if (sshSettingsModal.open) renderSSHSettings();
    if (sshLogModal.open) renderSSHLog();
    updateFilters();
    renderJobs();
    const current = detail && jobs.find(job => job.job_id === detail.job.job_id);
    if (current) updateDetail(detail, current);
  }
  function stopPoll() {
    poll?.abort();
    poll = undefined;
  }
  async function refresh(immediate = false) {
    if (!token || unlocking) return;
    if (pausePending || poll) {
      refreshQueued ||= immediate;
      return;
    }
    refreshQueued = false;
    const controller = new AbortController();
    poll = controller;
    by('refresh').setAttribute('aria-busy', 'true');
    try {
      const snapshot = await loadDashboard(controller.signal);
      if (poll !== controller) return;
      renderDashboard(snapshot);
      connection(true);
      if (by('error').dataset.source === 'poll') by('error').textContent = '';
    } catch (error) {
      if (poll !== controller) return;
      connection(false);
      by('error').dataset.source = 'poll';
      report(error, by('error'), '找不到 Banyan 主机。', '主机暂时无法连接，请稍后重试。');
    } finally {
      if (poll === controller) {
        stopPoll();
        by('refresh').removeAttribute('aria-busy');
        if (refreshQueued) void refresh();
      }
    }
  }
  function scheduleEventRefresh(signal) {
    dashboardRefreshPending = true;
    scheduleRefreshFlush(signal);
  }
  function scheduleMonitorRefresh(event, signal) {
    if (event === 'ready' || event === 'watchdog.alert' ||
        (watchdogDrawer.open && ['job.updated', 'node.online', 'node.offline'].includes(event))) {
      monitorRefreshes.add(loadWatchdog);
    }
    if (event === 'ready' || event === 'workflow.updated') monitorRefreshes.add(refreshWorkflows);
    if (event === 'ready' || event === 'thread.updated' || event.startsWith('router.') || event.startsWith('trigger.')) {
      monitorRefreshes.add(refreshRouter);
    }
    if (monitorRefreshes.size) scheduleRefreshFlush(signal);
  }
  function scheduleRefreshFlush(signal) {
    if (eventRefreshTimer !== undefined || signal.aborted) return;
    eventRefreshTimer = setTimeout(() => {
      eventRefreshTimer = undefined;
      if (signal.aborted) return;
      if (dashboardRefreshPending) void refresh(true);
      dashboardRefreshPending = false;
      for (const update of monitorRefreshes) void update();
      monitorRefreshes.clear();
    }, 150);
  }
  function waitToReconnect(delay, signal) {
    return new Promise(resolve => {
      if (signal.aborted) {
        resolve();
        return;
      }
      const timer = setTimeout(finish, delay);
      function finish() {
        clearTimeout(timer);
        signal.removeEventListener('abort', finish);
        resolve();
      }
      signal.addEventListener('abort', finish, {once: true});
    });
  }
  async function watchDashboard(signal) {
    let delay = 1000;
    while (!signal.aborted) {
      let reader;
      let connectedAt;
      try {
        const response = await request('/api/events', {signal, stream: true});
        reader = response.body.getReader();
        connectedAt = Date.now();
        await readEvents(reader, event => {
          if (signal.aborted) return false;
          if (dashboardEvents.has(event)) scheduleEventRefresh(signal);
          scheduleMonitorRefresh(event, signal);
          return true;
        });
      } catch (error) {
        if (!signal.aborted && error.status === 401) {
          lock(errorText(error));
          return;
        }
      } finally {
        if (reader) await reader.cancel().catch(() => {});
      }
      if (connectedAt !== undefined && Date.now() - connectedAt >= 15_000) delay = 1000;
      await waitToReconnect(delay, signal);
      delay = Math.min(delay * 2, 30_000);
    }
  }
  async function readEvents(reader, handle) {
    const decoder = new TextDecoder();
    let pending = '';
    let event = '';
    let data = [];
    for (;;) {
      const {done, value} = await reader.read();
      if (done) return;
      pending += decoder.decode(value, {stream: true});
      let start = 0;
      for (let end; (end = pending.indexOf('\n', start)) !== -1; start = end + 1) {
        const line = pending.slice(start, end).replace(/\r$/, '');
        if (line.startsWith('event:')) event = line.slice(6).trimStart();
        else if (line.startsWith('data:')) data.push(line.slice(5).replace(/^ /, ''));
        else if (line === '') {
          if (data.length && !handle(event, data.join('\n'))) return;
          event = '';
          data = [];
        }
      }
      pending = pending.slice(start);
    }
  }

  function size(value) {
    let amount = Number(value) || 0;
    const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
    let unit = 0;
    while (amount >= 1024 && unit < units.length - 1) {
      amount /= 1024;
      unit++;
    }
    return new Intl.NumberFormat('zh-CN', {maximumFractionDigits: unit ? 1 : 0}).format(amount) + ' ' + units[unit];
  }
  function duration(milliseconds) {
    if (milliseconds == null) return '—';
    if (milliseconds < 1000) return milliseconds + ' 毫秒';
    const seconds = Math.floor(milliseconds / 1000);
    if (seconds < 60) return (milliseconds / 1000).toFixed(1) + ' 秒';
    const minutes = Math.floor(seconds / 60);
    if (minutes < 60) return minutes + ' 分 ' + (seconds % 60) + ' 秒';
    return Math.floor(minutes / 60) + ' 时 ' + (minutes % 60) + ' 分';
  }

  function dot(pulse = false) {
    const element = make('span', undefined, pulse ? 'dot pulse' : 'dot');
    element.setAttribute('aria-hidden', 'true');
    return element;
  }
  function badge(text, tone, withDot = false, pulse = false) {
    const element = make('span', text, 'badge' + (tone ? ' ' + tone : ''));
    if (withDot) element.prepend(dot(pulse));
    return element;
  }
  function findFocus(root, key) {
    if (!root || !key) return undefined;
    return [...root.querySelectorAll('[data-focus-key]')].find(element => element.dataset.focusKey === key);
  }
  const postJSON = body => ({method: 'POST', hubError: true, body: JSON.stringify(body)});
  const localTime = value => value ? new Date(value).toLocaleString('zh-CN', {hour12: false}) : '—';
  const metaLine = (...values) => make('p', values.filter(Boolean).join(' · '), 'panel-note muted');

  function reportPanel(error, target) {
    if (error.status === 401) report(error, target);
    else target.textContent = error.detail || errorText(error);
  }
  function stopPanelRead(key) {
    panelReads.get(key)?.abort();
    panelReads.delete(key);
  }
  async function readPanel(key, load, render, notice, onlyIdle = false) {
    if (onlyIdle && panelReads.has(key)) return;
    stopPanelRead(key);
    const controller = new AbortController();
    panelReads.set(key, controller);
    const scope = session;
    const current = () => !controller.signal.aborted && !scope.signal.aborted;
    try {
      const value = await load(controller.signal);
      if (!current()) return;
      render(value);
      if (notice.dataset.readError === key) {
        notice.textContent = '';
        delete notice.dataset.readError;
      }
    } catch (error) {
      if (!current()) return;
      reportPanel(error, notice);
      notice.dataset.readError = key;
    } finally {
      if (panelReads.get(key) === controller) panelReads.delete(key);
    }
  }
  function setPanelBusy(dialog, busy) {
    for (const control of dialog.querySelectorAll('[data-write]')) control.disabled = busy;
  }
  async function runPanelAction(dialog, notice, operation) {
    if (panelActions.has(dialog)) return;
    const scope = session;
    const focused = document.activeElement;
    panelActions.set(dialog, scope);
    setPanelBusy(dialog, true);
    notice.textContent = '';
    delete notice.dataset.readError;
    try {
      await operation(scope.signal);
    } catch (error) {
      if (!scope.signal.aborted && (dialog.open || error.status === 401)) {
        delete notice.dataset.readError;
        reportPanel(error, notice);
      }
    } finally {
      if (panelActions.get(dialog) === scope) {
        panelActions.delete(dialog);
        setPanelBusy(dialog, false);
        if (dialog.open && document.activeElement === document.body) {
          const control = focused?.isConnected ? focused : findFocus(dialog, focused?.dataset.focusKey);
          (control || dialog.querySelector('[data-close-panel]'))?.focus({preventScroll: true});
        }
      }
    }
  }
  function panelAction(dialog, text, key, handler, className) {
    const control = button(text, handler, className);
    control.dataset.write = '';
    control.dataset.focusKey = key;
    control.disabled = panelActions.has(dialog);
    return control;
  }
  function renderPanelList(root, records, row, emptyText) {
    const focusKey = root.contains(document.activeElement) && document.activeElement.dataset.focusKey;
    const content = document.createDocumentFragment();
    for (const record of records || []) content.append(row(record));
    if (!content.childNodes.length) content.append(make('p', emptyText, 'empty'));
    root.replaceChildren(content);
    findFocus(root, focusKey)?.focus({preventScroll: true});
  }
  function recordLink(text, key, detailID, handler) {
    const control = button(text, handler, 'quiet text-control mono');
    control.dataset.focusKey = key;
    control.setAttribute('aria-controls', detailID);
    if (detailID !== 'router-thread') control.setAttribute('aria-haspopup', 'dialog');
    return control;
  }

  function resetMonitorPanels() {
    for (const key of panelReads.keys()) stopPanelRead(key);
    for (const dialog of monitorDialogs) {
      dialog.close();
      panelActions.delete(dialog);
      setPanelBusy(dialog, false);
    }
    workflowDetail = workflowOpener = threadRef = tokenVisit = undefined;
    selectJobView(false);
    selectRouterView(false);
    closeRouterThread();
    clearIssuedToken();
    by('trigger-form').reset();
    by('trigger-test').open = false;
    by('token-form').reset();
    by('watchdog-count').hidden = by('trigger-result').hidden = true;
    by('open-watchdog').classList.remove('attention');
    for (const id of ['watchdog-count', 'watchdog-status', 'watchdog-jobs', 'watchdog-alerts', 'workflows', 'workflow-meta',
      'workflow-stages', 'file-overlaps', 'router-status', 'router-threads', 'router-triggers', 'router-thread-title',
      'router-thread-triggers', 'trigger-result', 'token-list', 'token-feedback', 'watchdog-error', 'workflow-list-error',
      'workflow-error', 'router-error', 'router-thread-error', 'trigger-error', 'token-error']) {
      const element = by(id);
      element.replaceChildren();
      delete element.dataset.readError;
    }
  }

  function resetCopy(control) {
    const state = copyTimers.get(control);
    if (!state) return;
    clearTimeout(state.timer);
    control.querySelector('span').textContent = state.label;
    control.removeAttribute('data-copied');
    copyTimers.delete(control);
  }
  async function copyText(control, value, feedback) {
    const scope = session;
    const dialog = control.closest('dialog');
    resetCopy(control);
    const label = control.querySelector('span').textContent;
    const state = {label};
    copyTimers.set(control, state);
    feedback.textContent = '';
    const isCurrent = () => !scope.signal.aborted && dialog?.open && control.isConnected && copyTimers.get(control) === state;
    let copied = false;
    try {
      await navigator.clipboard.writeText(value);
      copied = true;
    } catch {
      if (!isCurrent()) return;
      const temp = make('textarea', undefined, 'visually-hidden');
      temp.value = value;
      temp.readOnly = true;
      dialog.append(temp);
      temp.select();
      try { copied = document.execCommand('copy'); } catch {}
      temp.remove();
      control.focus({preventScroll: true});
    }
    if (!isCurrent()) return;
    if (!copied) {
      feedback.textContent = '无法写入剪贴板，请重试。';
      return;
    }
    control.querySelector('span').textContent = '已复制 ✓';
    control.dataset.copied = '';
    feedback.textContent = '已复制';
    state.timer = setTimeout(() => {
      resetCopy(control);
      feedback.textContent = '';
    }, 1800);
  }
  function dismissible(dialog, close) {
    dialog.addEventListener('cancel', event => {
      event.preventDefault();
      close();
    });
    let downOnBackdrop = false;
    dialog.addEventListener('pointerdown', event => { downOnBackdrop = event.target === dialog; });
    dialog.addEventListener('click', event => {
      if (event.target === dialog && downOnBackdrop) close();
      downOnBackdrop = false;
    });
  }

  function bindPanelClose(dialog, opener, cleanup = () => {}) {
    const close = () => {
      dialog.close();
      cleanup();
      const control = typeof opener === 'function' ? opener() : opener;
      control?.focus({preventScroll: true});
    };
    dialog.querySelector('[data-close-panel]').addEventListener('click', close);
    dismissible(dialog, close);
  }
