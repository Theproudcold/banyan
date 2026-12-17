  const roleNames = {workstation: '工作站', runner: '执行机', server: '服务器'};
  const systemName = os => ({windows: 'Windows', linux: 'Linux', darwin: 'macOS'}[os] || os);
  const refreshingNodes = new Set();
  let tokenVisit;
  let templateIndex = 0;
  const nodeName = id => status?.nodes?.find(node => node.node_id === id)?.name || id || '—';
  const tokenPath = '/api/tokens';
  const ps = value => "'" + value.replace(/['‘’‚‛]/g, quote => quote + quote) + "'";
  const sh = value => "'" + value.replaceAll("'", "'\"'\"'") + "'";
  async function setPause(paused, nodeID, action) {
    if (!status || pausePending) return;
    if (action === 'stop' && !window.confirm('暂停' + (nodeID || '整个集群') + '并取消所有未完成的任务？')) return;
    const scope = session;
    const source = document.activeElement;
    pausePending = true;
    stopPoll();
    const note = by('node-detail').open ? by('node-message') : by('error');
    note.textContent = '';
    by('pause-all').disabled = true;
    for (const control of document.querySelectorAll('[data-pause-node], #resume-all')) control.disabled = true;
    try {
      const nextStatus = await api(action ? '/api/maintenance' : '/api/kill-switch', {
        method: 'POST', body: JSON.stringify({...(action ? {action} : {paused}), ...(nodeID ? {node_id: nodeID} : {})})
      });
      if (!scope.signal.aborted) status = nextStatus;
    } catch (error) {
      if (!scope.signal.aborted) {
          delete note.dataset.source;
          report(error, note, '找不到该设备。');
      }
    } finally {
      if (!scope.signal.aborted) {
        pausePending = false;
        renderStatus();
        if (source !== document.body && document.activeElement === document.body) {
          (nodeID ? findFocus(by('nodes'), source.dataset.focusKey) : by('pause-all'))?.focus({preventScroll: true});
        }
        void refresh(true);
      }
    }
  }

  async function refreshNodeCapabilities(id) {
    if (!status?.nodes?.some(node => node.node_id === id && node.online) || refreshingNodes.has(id)) return;
    const scope = session;
    const focusKey = document.activeElement?.dataset.focusKey;
    const errorNote = by('node-detail').open ? by('node-message') : by('error');
    refreshingNodes.add(id);
    errorNote.textContent = '';
    renderStatus();
    try {
      const changed = await api('/api/nodes/' + encodeURIComponent(id) + '/refresh', {
        method: 'POST', body: JSON.stringify({deep: true})
      });
      if (scope.signal.aborted) return;
      if (changed?.node_id !== id) {
        delete errorNote.dataset.source;
        errorNote.textContent = '主机返回的设备编号不匹配。';
        return;
      }
      stopPoll();
      status.nodes = status.nodes.map(node => node.node_id === id ? changed : node);
    } catch (error) {
      if (!scope.signal.aborted) {
        delete errorNote.dataset.source;
        report(error, errorNote, '找不到该设备。');
      }
    } finally {
      if (!scope.signal.aborted) {
        refreshingNodes.delete(id);
        renderStatus();
        if (document.activeElement === document.body) findFocus(by('nodes'), focusKey)?.focus({preventScroll: true});
        void refresh(true);
      }
    }
  }
  function percent(value) {
    return Math.max(0, Math.min(100, Number(value) || 0));
  }
  function meter(label, text, value) {
    const track = make('div');
    const caption = make('div', undefined, 'usage numeric');
    caption.append(make('span', label), make('span', text));
    const bar = make('progress');
    bar.max = 100;
    bar.value = percent(value);
    if (bar.value > 85) bar.classList.add('bad');
    else if (bar.value >= 65) bar.classList.add('warn');
    bar.setAttribute('aria-label', label);
    track.append(caption, bar);
    return track;
  }
  function renderStatus() {
    const hubHost = [status.hub_name, location.host].filter(Boolean).join(' · ');
    const connectionHost = by('connection-host');
    connectionHost.textContent = status.hub_name || location.host;
    connectionHost.title = hubHost;
    const nodes = status.nodes || [];
    const hosts = new Map(sshHosts.map(host => [host.config.id, host]));
    const registered = new Set(nodes.map(node => node.node_id));
    const unregistered = sshHosts.filter(host => !registered.has(host.config.id));
    const count = nodes.length + unregistered.length;
    const online = nodes.filter(node => node.online);
    const stats = status.stats || {};
    const saved = Number(stats.total_saved_bytes) || 0;
    const savings = stats.total_raw_bytes ? ' · ' + percent(100 * saved / stats.total_raw_bytes).toFixed(0) + '%' : '';
    by('online').textContent = online.length + ' / ' + count;
    by('saved').textContent = size(saved) + savings;
    by('saved').title = '原始 ' + size(stats.total_raw_bytes) + ' / 返回 ' + size(stats.total_returned_bytes);
    const cluster = by('cluster-state');
    const paused = status.global_paused;
    cluster.className = 'cluster-state ' + (paused || status.global_drain ? 'warn' : 'ok');
    cluster.replaceChildren(dot(), paused ? '已全局暂停' : status.global_drain ? (status.drained ? '全局已排空' : '全局排空中') : '正常接单');
    by('drain-all').textContent = status.global_drain ? '退出全局维护' : '全局维护';
    if (status.bridge_regions?.length) {
      const regions = status.bridge_regions;
      cluster.append(' · 中继 ' + regions.filter(r => r.ready).length + '/' + regions.length);
      cluster.title = regions.map(r => r.name + (r.ready ? ' · ' + r.handshake_ms + ' ms' : ' · 离线') + (r.mobile_ready ? ' · 手机就绪' : '')).join('\n');
    } else cluster.title = '';
    const toggle = by('pause-all');
    toggle.textContent = paused ? '恢复分派' : '全部暂停';
    toggle.className = paused ? 'primary' : 'danger';
    toggle.disabled = by('resume-all').disabled = pausePending;
    by('paused-note').hidden = !paused;
    renderDeviceGrid(nodes, hosts, unregistered);
  }

  function renderDeviceGrid(nodes, hosts, unregistered) {
    const activeByNode = new Map();
    for (const job of dashboardJobs()) {
      if (!jobActive(job)) continue;
      if (!activeByNode.has(job.node_id)) activeByNode.set(job.node_id, []);
      activeByNode.get(job.node_id).push(job);
    }
    const devices = nodes.map(node => deviceSummary(node, hosts.get(node.node_id), activeByNode.get(node.node_id)));
    for (const host of unregistered) devices.push(deviceSummary({node_id: host.config.id}, host));
    const count = devices.reduce((sum, device) => sum + device.running, 0);
    by('active').textContent = count;
    by('active').hidden = count === 0;
    by('running-jobs').textContent = count + ' 项任务运行中';
    const query = by('device-search').value.trim().toLowerCase();
    const matches = devices.filter(device => device.search.includes(query));
    for (const filter of by('device-filters').children) {
      const state = filter.dataset.state;
      filter.setAttribute('aria-pressed', state === deviceFilter);
      filter.querySelector('span').textContent = matches.filter(device => device[state]).length;
    }
    const grid = by('nodes');
    const focusKey = grid.contains(document.activeElement) && document.activeElement.dataset.focusKey;
    grid.replaceChildren(...matches.filter(device => device[deviceFilter]).map(nodeCard));
    if (!devices.length) grid.append(make('p', '还没有设备。点击「添加设备」接入第一台副机。', 'empty'));
    else if (!grid.childElementCount) {
      const empty = make('div', '没有符合条件的设备。', 'empty');
      empty.append(button('清除筛选', clearDeviceFilters, 'quiet'));
      grid.append(empty);
    }
    findFocus(grid, focusKey)?.focus({preventScroll: true});
    if (by('node-detail').open) renderNodeDetail(devices.find(device => device.id === inspectedNode));
  }

  function deviceSummary(node, host, tasks = []) {
    const id = node.node_id;
    const name = node.name || host?.config.name || id;
    const capabilities = (node.plugins || []).map(plugin => plugin.name);
    for (const agent of node.agents || []) if (agent.status === 'ready') capabilities.push(agent.name);
    const env = node.env?.devices;
    if (env?.gpu_available) capabilities.push('GPU');
    if (env?.docker_ready) capabilities.push('Docker');
    if (env?.adb_authorized) capabilities.push('ADB · ' + env.adb_authorized + ' 台');
    if (node.metrics?.interactive_desktop_ok) capabilities.push('图形桌面');
    const active = node.online ? tasks : [];
    const running = node.online ? Math.max(Number(node.metrics?.active_jobs) || 0, active.length) : 0;
    const paused = node.online && (node.paused || status.global_paused);
    const search = [id, name, node.remote_addr, node.os, systemName(node.os), node.arch, node.role, host && sshTarget(host),
      ...capabilities, ...(node.capabilities || [])].join(' ').toLowerCase();
    return {node, id, name, host, capabilities, active, search, all: true, paused, running,
      offline: !node.online, idle: node.online && !paused && !node.draining && !running};
  }

  function machineArt(node) {
    const kind = node.env?.devices?.gpu_available ? 'gpu' :
      node.role === 'server' || node.os === 'linux' ? 'server' :
      node.os === 'darwin' ? (node.role === 'runner' ? 'mini' : 'laptop') : 'desktop';
    const art = by('device-art').content.querySelector('.art-' + kind + ' svg').cloneNode(true);
    art.classList.add('machine');
    art.setAttribute('aria-hidden', 'true');
    return art;
  }

  function nodeCard(device) {
    const {node, host, id, name, capabilities, running, paused, offline, active} = device;
    const card = make('article', undefined, 'node' + (offline ? ' offline' : ''));
    const head = make('div', undefined, 'node-head');
    const inspect = () => {
      inspectedNode = id;
      renderNodeDetail(device);
      by('node-detail').showModal();
    };
    const main = button('', inspect, 'device-title quiet');
    main.dataset.focusKey = 'device:' + id;
    main.setAttribute('aria-label', '查看 ' + name + ' 详情');
    const identity = make('span', undefined, 'node-identity');
    identity.append(make('strong', name), make('span', [systemName(node.os), node.arch].filter(Boolean).join(' · ') ||
      (host ? sshTarget(host) : '系统未知'), 'muted'));
    main.append(machineArt(node), identity);
    main.title = [name, id, node.remote_addr].filter(Boolean).join(' · ');
    const more = button('', inspect, 'quiet icon-only');
    more.dataset.focusKey = 'more:' + id;
    more.setAttribute('aria-label', name + ' 更多操作');
    more.append(icon('more'));
    head.append(main, more);
    const metrics = node.metrics || {};
    const meters = make('div', undefined, 'meters');
    const memory = metrics.mem_total_mb ? 100 * metrics.mem_used_mb / metrics.mem_total_mb : null;
    for (const [label, value] of [['CPU', metrics.cpu_percent], ['内存', memory]]) {
      meters.append(meter(label, !offline && value != null ? Math.round(percent(value)) + '%' : '—', offline ? 0 : value));
    }
    const info = make('div', undefined, 'cap-line');
    const copy = offline ? (host?.last_error || (host ? sshTarget(host) : '等待设备重新连接')) :
      (paused && running ? '暂停接单 · ' : '') + (capabilities.join(' · ') || roleNames[node.role] || '通用任务');
    info.append(icon('cube'), make('span', copy));
    info.title = copy;
    const foot = make('div', undefined, 'device-foot');
    const state = offline ? '离线' : node.draining ? (node.drained ? '可维护' : '排空中') : running ? '运行中' : paused ? '已暂停' : '空闲';
    const label = make('span', undefined, offline ? 'muted' : paused && !running ? 'warn' : 'ok');
    label.append(running ? icon('activity') : paused ? icon('pause') : dot(), state);
    let action;
    if (offline) {
      action = button('连接详情', inspect, 'quiet');
    } else if (running === 1 && active.length === 1) {
      action = button('', event => void openJob(active[0], 'live', event.currentTarget), 'quiet');
      action.append(make('span', jobTitle(active[0])));
      action.title = '查看实时日志 · ' + jobTitle(active[0]);
    } else if (paused && !status.global_paused && !running) {
      action = button('恢复接单', () => void setPause(false, id), 'quiet');
      action.disabled = pausePending;
      action.dataset.pauseNode = id;
    } else {
      action = button(running ? '查看 ' + running + ' 项任务' : '查看任务', () => viewNodeJobs(id, !!running), 'quiet');
    }
    action.dataset.focusKey = 'action:' + id;
    action.append(icon('expand'));
    foot.append(label, action);
    card.append(head, meters, info, foot);
    return card;
  }

  function renderNodeDetail(device) {
    const root = by('node-info');
    const focus = root.contains(document.activeElement) && document.activeElement.dataset.focusKey;
    if (!device) {
      root.replaceChildren(make('p', '设备已移除。', 'muted'));
      return;
    }
    const {node, host} = device;
    const card = host && !node.online ? offlineSSHCard(host, node.remote_addr) : nodeDetail(node, host);
    root.replaceChildren(card);
    findFocus(root, focus)?.focus({preventScroll: true});
  }
  function appendNodeIdentity(identity, name, id, address) {
    if (address || (id && id !== name)) {
      identity.append(make('p', [id, address].filter(Boolean).join(' · '), 'muted mono'));
    }
  }
  function nodeDetail(node, host) {
    const {node_id: id, online, paused, metrics = {}} = node;
    const stopped = paused || status.global_paused || node.draining;
    const card = make('article', undefined, 'node');
    const head = make('div', undefined, 'node-head');
    const thumb = make('span', undefined, 'node-thumb');
    thumb.append(machineArt(node));
    const identity = make('div', undefined, 'node-identity');
    const name = node.name || id;
    identity.append(make('h3', name));
    appendNodeIdentity(identity, name, id, node.remote_addr);
    identity.append(make('p', [systemName(node.os), node.arch].filter(Boolean).join(' / ') || '系统未知', 'muted'));
    head.append(thumb, identity, badge(!online ? '离线' : node.draining ? (node.drained ? '可维护' : '排空中') : stopped ? '已暂停' : '在线', !online ? '' : stopped ? 'warn' : 'ok', true, online && !stopped));

    const meters = make('div', undefined, 'meters');
    const cpu = metrics.cpu_percent == null ? '—' : percent(metrics.cpu_percent).toFixed(1) + '%';
    const memory = metrics.mem_total_mb;
    const memoryText = memory ? size(metrics.mem_used_mb * 1048576) + ' / ' + size(memory * 1048576) : '—';
    meters.append(meter('CPU', online ? cpu : '—', online ? metrics.cpu_percent : 0),
      meter('内存', online ? memoryText : '—', online && memory ? 100 * metrics.mem_used_mb / memory : 0));

    const deviceInfo = make('div');
    const labels = make('div', undefined, 'labels');
    const ready = metrics.interactive_desktop_ok;
    const desktop = badge(!online ? '桌面状态未知' : ready ? '桌面就绪' : '桌面不可用', !online ? '' : ready ? 'ok' : 'warn');
    labels.append(badge(Object.hasOwn(roleNames, node.role) ? roleNames[node.role] : '设备'), desktop);
    for (const plugin of node.plugins || []) labels.append(badge(plugin.name));
    if (online) {
      const authNames = {authenticated: '已检测到凭据', unauthenticated: '尚未认证', unknown: '认证状态未知'};
      for (const agent of node.agents || []) {
        if (agent.status !== 'ready' && agent.status !== 'degraded') continue;
        const ready = agent.status === 'ready';
        const label = badge(ready ? agent.name : agent.name + ' · 未就绪', ready ? 'ok' : 'warn');
        label.title = [agent.version, Object.hasOwn(authNames, agent.auth_status) ? authNames[agent.auth_status] : '', agent.detail].filter(Boolean).join(' · ');
        labels.append(label);
      }
      const devices = node.env?.devices;
      if (devices?.gpu_available) labels.append(badge('GPU', 'ok'));
      if (devices?.docker_ready) labels.append(badge('Docker', 'ok'));
      if (devices?.adb_authorized > 0) labels.append(badge('ADB · ' + devices.adb_authorized + ' 台', 'ok'));
    }
    deviceInfo.append(labels);
    const net = node.network;
    if (net?.path) deviceInfo.append(make('p', [net.path, net.region, net.rtt_ms ? 'RTT ' + net.rtt_ms.toFixed(1) + ' ms' : '',
      net.to_worker_bps ? '下行 ' + size(net.to_worker_bps) + '/s' : '', net.to_hub_bps ? '上行 ' + size(net.to_hub_bps) + '/s' : '',
      '10 分钟重连 ' + (net.reconnects_10m || 0) + ' 次', net.cache_probes ? 'Git 命中 ' + (net.cache_hits || 0) + '/' + net.cache_probes : ''].filter(Boolean).join(' · '), 'muted'));
    if (online && !ready && metrics.desktop_warning) {
      deviceInfo.append(make('p', metrics.desktop_warning, 'desktop-note'));
    }

    const foot = make('div', undefined, 'node-foot');
    const actions = make('div', undefined, 'actions');
    const view = button('查看任务', () => viewNodeJobs(id), 'quiet');
    view.dataset.focusKey = 'view:' + id;
    view.setAttribute('aria-label', '查看 ' + name + ' 的任务');
    const toggle = button(paused ? '恢复接单' : '暂停接单', () => requestPause(node), paused ? '' : 'danger');
    toggle.dataset.focusKey = 'pause:' + id;
    toggle.dataset.pauseNode = id;
    toggle.disabled = !online || status.global_paused || pausePending;
    if (status.global_paused) toggle.title = '恢复全局分派后可操作';
    actions.append(view);
    if (online) {
      const refreshing = refreshingNodes.has(id);
      const refresh = button(refreshing ? '正在刷新…' : '刷新能力', () => void refreshNodeCapabilities(id), 'quiet');
      refresh.dataset.focusKey = 'refresh:' + id;
      refresh.disabled = refreshing;
      refresh.setAttribute('aria-busy', refreshing);
      actions.append(refresh);
    }
    actions.append(toggle);
    actions.append(button(node.node_drain ? '退出维护' : '进入维护', () => void setPause(null, id, node.node_drain ? 'resume' : 'drain'), 'quiet'));
    actions.append(button('紧急停止', () => void setPause(null, id, 'stop'), 'danger'));
    const active = make('small', (metrics.active_jobs || 0) + ' 个任务运行中', 'numeric');
    foot.append(active, actions);
    card.append(head, meters, deviceInfo);
    for (const job of dashboardJobs().filter(job => job.node_id === id && jobActive(job))) {
      const link = button(jobTitle(job) + ' · 实时日志', event => void openJob(job, 'live', event.currentTarget), 'quiet job-link');
      link.dataset.focusKey = 'active:' + job.job_id;
      card.append(link);
    }
    card.append(foot);
    if (host) {
      labels.append(sshModeBadge(host));
      identity.append(make('p', sshTarget(host), 'muted mono ssh-target'));
      appendSSHDetails(card, host, true);
    }
    return card;
  }

  function nodeLabel(id) {
    const name = nodeName(id);
    return id && name !== id ? name + ' (' + id + ')' : name;
  }
  function loadTokens() {
    return readPanel('tokens', signal => api(tokenPath, {signal}), records => {
      renderPanelList(by('token-list'), records, tokenRow, '暂无节点令牌。');
    }, by('token-error'));
  }
  function tokenRow(info) {
    const row = make('article', undefined, 'panel-record');
    const configured = info.source === 'config';
    if (info.scope) row.append(metaLine(info.scope, info.target || '', info.device_pin?.slice(0, 16) || ''));
    if (info.mobile_until) row.append(metaLine('手机会话', '有效期至 ' + localTime(new Date(info.mobile_until * 1000).toISOString())));
    row.append(make('strong', info.node_id, 'mono'), metaLine(configured ? '来自配置文件' : '动态签发',
      '创建时间 ' + localTime(info.created_at)));
    if (info.source === 'store') {
      const actions = make('div', undefined, 'actions');
      actions.append(panelAction(tokenModal, '吊销并断开', 'revoke:' + info.node_id,
        () => void revokeToken(info.node_id), 'danger'));
      row.append(actions);
    }
    return row;
  }
  let inviteURL, inviteLink, inviteExpiry;
  function clearInvite() {
    clearTimeout(inviteExpiry);
    if (inviteURL) URL.revokeObjectURL(inviteURL);
    inviteURL = inviteLink = '';
    by('invite-qr').removeAttribute('src');
    by('download-invite').removeAttribute('href');
    by('invite-result').hidden = true;
    by('invite-feedback').textContent = '';
    resetCopy(by('copy-invite'));
  }
  function updateInviteType(event) {
    clearInvite();
    const mobile = by('invite-type').value === 'mobile';
    by('invite-hub-field').hidden = by('invite-hub').disabled = mobile;
    by('invite-phone-origin').hidden = !mobile;
    by('invite-phone-origin').textContent = status?.mobile_url || '';
    const role = by('invite-role');
    role.options[0].disabled = mobile;
    if (mobile && (event?.target === by('invite-type') || role.value === 'worker')) role.value = 'viewer';
    by('invite-node-field').hidden = role.value !== 'operator';
  }
  function issueInvite() {
    const visit = tokenVisit;
    return runPanelAction(tokenModal, by('token-error'), async signal => {
      clearInvite();
      const scope = by('invite-role').value;
      const target = scope === 'operator' ? by('invite-node').value.trim() : '';
      const mobile = by('invite-type').value === 'mobile';
      const value = await api('/api/invites', {...postJSON({scope, target, mobile, hub: by('invite-hub').value.trim()}), signal});
      if (signal.aborted || tokenVisit !== visit || !tokenModal.open) return;
      inviteLink = value.link;
      const raw = Uint8Array.from(atob(value.qr_png), c => c.charCodeAt(0));
      inviteURL = URL.createObjectURL(new Blob([raw], {type: 'image/png'}));
      by('invite-qr').src = by('download-invite').href = inviteURL;
      by('invite-time').textContent = scope + (target ? ' · ' + target : '') + ' · 有效期至 ' + localTime(value.expires_at);
      by('invite-result').hidden = false;
      inviteExpiry = setTimeout(clearInvite, Math.max(0, Date.parse(value.expires_at) - Date.now()));
    });
  }
  function clearIssuedToken() {
    clearInvite();
    by('token-issued').hidden = true;
    by('token-value').replaceChildren();
    delete by('token-value').dataset.nodeId;
    resetCopy(by('copy-worker-token'));
    resetCopy(by('copy-worker-init'));
    by('token-copy-status').textContent = '';
  }
  function issueToken(form) {
    const nodeID = form.elements.namedItem('node_id').value.trim();
    const visit = tokenVisit;
    return runPanelAction(tokenModal, by('token-error'), async signal => {
      clearIssuedToken();
      by('token-feedback').textContent = '';
      const issued = await api(tokenPath, {...postJSON({node_id: nodeID}), signal});
      if (signal.aborted) return;
      if (tokenModal.open && tokenVisit === visit) {
        const value = by('token-value');
        value.textContent = issued.token;
        value.dataset.nodeId = issued.node_id;
        by('token-issued').hidden = false;
        by('token-feedback').textContent = '已签发 ' + issued.node_id + ' 的令牌。';
      }
      if (tokenModal.open) void loadTokens();
      void refresh(true);
    });
  }
  function revokeToken(nodeID) {
    if (!window.confirm('吊销 ' + nodeID + ' 的令牌并断开设备连接？')) return;
    return runPanelAction(tokenModal, by('token-error'), async signal => {
      by('token-feedback').textContent = '';
      await request(tokenPath + '/' + encodeURIComponent(nodeID), {method: 'DELETE', hubError: true, signal});
      if (signal.aborted) return;
      if (by('token-value').dataset.nodeId === nodeID) clearIssuedToken();
      if (tokenModal.open) {
        by('token-feedback').textContent = '已吊销 ' + nodeID + ' 的令牌。';
        void loadTokens();
      }
      void refresh(true);
    });
  }
  function workerInitCommand() {
    const preset = by('token-preset').value;
    const quote = preset === 'win-runner' ? ps : sh;
    const address = by('token-hub-url').value.trim() || location.origin;
    const value = by('token-value');
    return 'banyan init --preset ' + preset + ' --hub-url ' + quote(address) +
      ' --node-id ' + quote(value.dataset.nodeId) + ' --token ' + quote(value.textContent) + '\nbanyan worker';
  }
  function snippet(index, key = 'YOUR_TOKEN') {
    const address = by('hub-url').value.trim() || location.origin;
    if ([0, 2, 3, 4].includes(index)) return JSON.stringify({mcpServers: {banyan: {command: 'banyan', args: ['mcp'], env: {BANYAN_HUB_URL: address, BANYAN_TOKEN: key}}}}, null, 2);
    if (index === 1) return '[mcp_servers.banyan]\ncommand = "banyan"\nargs = ["mcp"]\ntool_timeout_sec = 900\n\n[mcp_servers.banyan.env]\nBANYAN_HUB_URL = ' + JSON.stringify(address) + '\nBANYAN_TOKEN = ' + JSON.stringify(key);
    if (index === 5) return 'banyan init --preset win-runner --plugins playwright,windows-gui --hub-url ' + ps(address) + ' --token ' + ps(key) + '\nbanyan worker';
    return 'banyan init --preset linux-server --hub-url ' + sh(address) + ' --token ' + sh(key) + '\nbanyan worker';
  }
  function selectTemplate(index) {
    templateIndex = index;
    for (const [i, control] of [...by('connect-options').querySelectorAll('button')].entries()) {
      control.setAttribute('aria-pressed', i === index);
    }
    by('snippet').textContent = snippet(index);
    resetCopy(by('copy-config'));
    by('copy-status').textContent = '';
  }
  function closeConnect() {
    connectModal.close();
    resetCopy(by('copy-config'));
    by('copy-status').textContent = '';
    by('open-connect').focus({preventScroll: true});
  }
