  const roleNames = {workstation: '工作站', runner: '执行机', server: '服务器'};
  const systemName = os => ({windows: 'Windows', linux: 'Linux', darwin: 'macOS'}[os] || os);
  const refreshingNodes = new Set();
  const deviceGroup = id => Object.hasOwn(status?.device_groups || {}, id) ? status.device_groups[id] : {};
  const registrations = () => (status?.nodes || []).flatMap(n => [n, ...(deviceGroup(n.node_id).aliases || [])]);
  const nodeName = id => registrations().find(node => node.node_id === id)?.name || id || '—';

  async function setPause(paused, nodeID, action) {
    if (!status || pausePending) return;
    if (action === 'stop' && !window.confirm('暂停' + (nodeID ? nodeName(nodeID) : '整个集群') + '并取消所有未完成的任务？')) return;
    const scope = session;
    const source = document.activeElement;
    pausePending = true;
    stopPoll();
    const note = by('node-detail').open ? by('node-message') : by('cluster-menu').open ? by('cluster-error') : by('error');
    note.textContent = '';
    for (const control of document.querySelectorAll('[data-pause-node], #pause-all, #drain-all, #stop-all, #resume-all')) control.disabled = true;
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
    if (!registrations().some(node => node.node_id === id && node.online) || refreshingNodes.has(id)) return;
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
      for (const group of Object.values(status.device_groups || {})) {
        if (group.aliases) group.aliases = group.aliases.map(node => node.node_id === id ? changed : node);
      }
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
    const online = nodes.filter(node => node.online);
    const stats = status.stats || {};
    const saved = Number(stats.total_saved_bytes) || 0;
    const savings = stats.total_raw_bytes ? ' · ' + percent(100 * saved / stats.total_raw_bytes).toFixed(0) + '%' : '';
    by('online').textContent = online.length + ' / ' + nodes.length;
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
      cluster.title = regions.map(r => r.name + (r.ready ? ' · ' + r.handshake_ms + ' ms' : ' · 离线')).join('\n');
    } else cluster.title = '';
    const toggle = by('pause-all');
    toggle.textContent = paused ? '恢复分派' : '全部暂停';
    toggle.className = paused ? 'primary' : 'danger';
    toggle.disabled = by('drain-all').disabled = by('stop-all').disabled = by('resume-all').disabled = pausePending;
    by('paused-note').hidden = !paused;
    renderDeviceGrid(nodes);
  }

  function renderDeviceGrid(nodes) {
    const activeByNode = new Map();
    for (const job of dashboardJobs()) {
      if (!jobActive(job)) continue;
      if (!activeByNode.has(job.node_id)) activeByNode.set(job.node_id, []);
      activeByNode.get(job.node_id).push(job);
    }
    const devices = nodes.map(node => {
      const summary = deviceSummary(node, activeByNode.get(node.node_id));
      const group = deviceGroup(node.node_id);
      for (const alias of group.aliases || []) {
        const part = deviceSummary(alias, activeByNode.get(alias.node_id));
        summary.running += part.running;
        summary.active = summary.active.concat(part.active);
        summary.search += ' ' + part.search;
      }
      if (summary.running) summary.idle = false;
      return summary;
    });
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
    if (!devices.length) grid.append(make('p', '还没有设备。请在桌面端或命令行接入副机。', 'empty'));
    else if (!grid.childElementCount) {
      const empty = make('div', '没有符合条件的设备。', 'empty');
      empty.append(button('清除筛选', clearDeviceFilters, 'quiet'));
      grid.append(empty);
    }
    findFocus(grid, focusKey)?.focus({preventScroll: true});
    if (by('node-detail').open) renderNodeDetail(devices.find(device => device.id === inspectedNode ||
      deviceGroup(device.id).aliases?.some(member => member.node_id === inspectedNode)));
  }

  function deviceSummary(node, tasks = []) {
    const id = node.node_id;
    const name = node.name || id;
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
    const search = [id, name, node.remote_addr, node.os, systemName(node.os), node.arch, node.role,
      ...capabilities, ...(node.capabilities || [])].join(' ').toLowerCase();
    return {node, id, name, capabilities, active, search, all: true, paused, running,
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
    const {node, id, name, capabilities, running, paused, offline, active} = device;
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
    identity.append(make('strong', name), make('span', [systemName(node.os), node.arch].filter(Boolean).join(' · ') || '系统未知', 'muted'));
    const group = deviceGroup(id);
    if (group.candidates?.length) identity.append(badge('疑似重复', 'warn'));
    else if (group.legacy) identity.append(badge('身份未验证', 'warn'));
    else if (group.aliases?.length) identity.append(badge('已合并 ' + (group.aliases.length + 1) + ' 个注册', 'ok'));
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
    const copy = offline ? '等待设备重新连接' :
      (paused && running ? '暂停接单 · ' : '') + (capabilities.join(' · ') || roleNames[node.role] || '通用任务');
    info.append(icon('cube'), make('span', copy));
    info.title = copy;
    const foot = make('div', undefined, 'device-foot' + (running ? ' active' : ''));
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
      action = button(running ? '查看 ' + running + ' 项任务' : '查看任务', group.aliases?.length ? inspect : () => viewNodeJobs(id, !!running), 'quiet');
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
    const {node} = device;
    const card = nodeDetail(node);
    const id = node.node_id;
    const group = deviceGroup(id);
    const canEdit = !status.access?.scope || status.access.scope === 'admin';
    const controls = make('div');
    if (group.legacy) controls.append(make('p', '旧版注册的局域网地址、名称和系统信息相同，已临时折叠，设备身份尚未验证。', 'muted'));
    if (group.aliases?.length) {
      controls.append(make('p', '各注册的任务、权限和控制操作独立保留。', 'muted'));
      if (canEdit && group.confirmed) controls.append(button('撤销手动合并', () => void changeDeviceGroup(id, group), 'quiet'));
    }
    for (const otherID of group.candidates || []) {
      const other = status.nodes.find(n => n.node_id === otherID);
      if (!other) continue;
      const otherGroup = deviceGroup(otherID);
      controls.append(make('p', '疑似重复 · ' + [other.name, otherID, '公钥 ' + other.device_fingerprint.slice(0, 12)].filter(Boolean).join(' · ')));
      if (canEdit) controls.append(button('核对并合并', () => void changeDeviceGroup(id, group, otherID, otherGroup), 'quiet'));
    }
    root.replaceChildren(...(controls.childElementCount ? [controls] : []), card,
      ...(group.aliases || []).map(alias => nodeDetail(alias)));
    findFocus(root, focus)?.focus({preventScroll: true});
  }
  async function changeDeviceGroup(id, group, otherID, otherGroup) {
    const question = otherID ? id + ' 与 ' + otherID + ' 的硬件指纹相同，公钥不同。确认这两组注册属于同一台设备并合并显示？' :
      '确认撤销手动合并，按公钥重新分组？';
    if (!window.confirm(question + '\n原连接、权限和任务保持不变。')) return;
    const scope = session;
    const note = by('node-message');
    note.textContent = '';
    try {
      await request('/api/devices/group', {method: 'POST', body: JSON.stringify({
        action: otherID ? 'merge' : 'split', node_id: id, revision: group.revision,
        other_id: otherID, other_revision: otherGroup?.revision
      })});
    } catch (error) {
      if (scope.signal.aborted) return;
      if (error.status === 409) note.textContent = '设备身份或分组已变化，请刷新后重新确认。';
      else report(error, note);
    }
    if (!scope.signal.aborted) void refresh(true);
  }
  function appendNodeIdentity(identity, name, id, address) {
    if (address || (id && id !== name)) {
      identity.append(make('p', [id, address].filter(Boolean).join(' · '), 'muted mono'));
    }
  }
  function nodeDetail(node) {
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
    if (node.device_fingerprint) {
      const fingerprints = ['公钥 ' + node.device_fingerprint.slice(0, 12)];
      if (node.hardware_fingerprint) fingerprints.push('硬件 ' + node.hardware_fingerprint.slice(0, 12));
      identity.append(make('p', fingerprints.join(' · '), 'muted mono'));
    }
    if (node.hardware_changed) identity.append(badge('硬件指纹变化，请核对设备', 'warn'));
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
    const pathNames = {lan: '局域网直连', ipv6: 'IPv6 直连', p2p: '打洞直连', direct: '直连', bridge: '加密中继', ssh: 'SSH 穿透'};
    const net = node.network;
    if (net?.path) deviceInfo.append(make('p', [pathNames[net.path] || net.path, net.region, net.rtt_ms ? '延迟 ' + net.rtt_ms.toFixed(1) + ' ms' : '',
      net.to_worker_bps ? '下行 ' + size(net.to_worker_bps) + '/s' : '', net.to_hub_bps ? '上行 ' + size(net.to_hub_bps) + '/s' : '',
      net.reconnects_10m ? '10 分钟重连 ' + net.reconnects_10m + ' 次' : '', net.cache_probes ? 'Git 命中 ' + (net.cache_hits || 0) + '/' + net.cache_probes : ''].filter(Boolean).join(' · '), 'muted'));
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
    const drainButton = button(node.node_drain ? '退出维护' : '进入维护', () => void setPause(null, id, node.node_drain ? 'resume' : 'drain'), 'quiet');
    drainButton.dataset.pauseNode = id;
    drainButton.disabled = pausePending;
    const stopButton = button('紧急停止', () => void setPause(null, id, 'stop'), 'danger');
    stopButton.dataset.pauseNode = id;
    stopButton.disabled = pausePending;
    actions.append(drainButton, stopButton);
    const active = make('small', (metrics.active_jobs || 0) + ' 个任务运行中', 'numeric');
    foot.append(active, actions);
    card.append(head, meters, deviceInfo);
    for (const job of dashboardJobs().filter(job => job.node_id === id && jobActive(job))) {
      const link = button(jobTitle(job) + ' · 实时日志', event => void openJob(job, 'live', event.currentTarget), 'quiet job-link');
      link.dataset.focusKey = 'active:' + job.job_id;
      card.append(link);
    }
    card.append(foot);
    return card;
  }

  function nodeLabel(id) {
    const name = nodeName(id);
    return id && name !== id ? name + ' (' + id + ')' : name;
  }
