  const sshDialogTriggers = new WeakMap();
  const sshForm = by('ssh-host-form');
  const sshField = name => sshForm.elements.namedItem(name);
  const sshPath = '/api/ssh-hosts';
  const sshHostPath = id => sshPath + '/' + encodeURIComponent(id);
  let sshHosts = [];
  let sshSettings = {};
  let sshEditor;
  let sshRemoval;
  let sshLogID;
  const sshPending = new Set();
  const sshStates = {
    disconnected: '已断开', connecting: '连接中', probing: '检测中', deploying: '部署中',
    running: '运行中', reconnecting: '重连中', error: '连接失败'
  };
  function sshModeBadge(host) {
    return badge(host.config.mode === 'direct' ? 'SSH 直连' : 'SSH 穿透');
  }
  function sshTarget({config: cfg}) {
    if (!cfg.host) return cfg.ssh_config_alias || '—';
    const host = cfg.host.includes(':') && !cfg.host.startsWith('[') ? '[' + cfg.host + ']' : cfg.host;
    return (cfg.user ? cfg.user + '@' : '') + host + ':' + (cfg.port || 22);
  }
  function offlineSSHCard(host, address) {
    const card = make('article', undefined, 'node');
    const head = make('div', undefined, 'node-head');
    const thumb = make('span', undefined, 'node-thumb');
    thumb.append(icon('device'));
    const identity = make('div', undefined, 'node-identity');
    const name = host.config.name || host.config.id;
    identity.append(make('h3', name));
    appendNodeIdentity(identity, name, host.config.id, address);
    identity.append(make('p', sshTarget(host), 'muted mono ssh-target'));
    const moving = ['connecting', 'probing', 'deploying', 'reconnecting'].includes(host.state);
    const running = host.state === 'running';
    const tone = host.state === 'error' ? 'bad' : moving || running ? 'warn' : '';
    const label = running ? '等待设备上线' : Object.hasOwn(sshStates, host.state) ? sshStates[host.state] : '离线';
    head.append(thumb, identity, badge(label, tone, true, moving));
    card.append(head, sshModeBadge(host));
    appendSSHDetails(card, host, false);
    return card;
  }
  function appendSSHDetails(card, host, online) {
    const id = host.config.id;
    const readOnly = host.source === 'config';
    const active = online || ['connecting', 'probing', 'deploying', 'running', 'reconnecting'].includes(host.state);
    const pending = sshPending.has(id);
    if (host.deploy_note) card.append(make('p', host.deploy_note, 'muted panel-note'));
    if (host.last_error) card.append(make('p', host.last_error, 'bad panel-note'));
    const actions = make('div', undefined, 'node-foot actions');
    function control(label, key, handler, className, locked = false) {
      const item = button(label, handler, className);
      item.dataset.focusKey = 'ssh:' + key + ':' + id;
      item.disabled = locked || (pending && key !== 'log');
      if (locked) item.title = '来自 banyan.json';
      actions.append(item);
    }
    control(active ? '断开' : '连接', 'connection', () => void sshAction(id, active ? 'disconnect' : 'connect'));
    control('编辑', 'edit', () => void openSSHHost(host), 'quiet', readOnly);
    if (online) control('重新部署', 'redeploy', () => void sshAction(id, 'redeploy'));
    control('SSH 日志', 'log', () => openSSHLog(id), 'quiet');
    control('移除', 'remove', () => openSSHRemoval(host), 'danger', readOnly);
    if (readOnly) actions.append(make('small', '来自 banyan.json'));
    card.append(actions);
  }

  function sshError(error, target) {
    if (error.status === 401) lock(errorText(error));
    else target.textContent = error.detail || errorText(error, '找不到该 SSH 云主机。');
  }
  async function sshAction(id, action) {
    if (sshPending.has(id)) return;
    const scope = session;
    const focusKey = document.activeElement.dataset.focusKey;
    sshPending.add(id);
    const target = by('node-message');
    delete target.dataset.source;
    target.textContent = '';
    for (const item of by('node-info').querySelectorAll('[data-focus-key]')) {
      if (item.dataset.focusKey.startsWith('ssh:') && item.dataset.focusKey.endsWith(':' + id) &&
          item.dataset.focusKey !== 'ssh:log:' + id) item.disabled = true;
    }
    try {
      await request(sshHostPath(id) + '/' + action, {method: 'POST', hubError: true, timeout: 145_000});
    } catch (error) {
      if (!scope.signal.aborted) sshError(error, target);
    } finally {
      if (!scope.signal.aborted) {
        sshPending.delete(id);
        renderStatus();
        if (document.activeElement === document.body) findFocus(by('node-info'), focusKey)?.focus({preventScroll: true});
        void refresh(true);
      }
    }
  }

  const sshTextFields = [
    'id', 'name', 'ssh_config_alias', 'host', 'user', 'auth_type', 'key_path', 'proxy_jump', 'mode',
    'direct_hub_url', 'direct_tls_ca', 'workspace_root', 'binary_mirror_url', 'local_binary_path', 'codex_bin'
  ];
  const sshListFields = ['capabilities', 'plugins'];
  function sshCredentialKind() {
    const cfg = sshEditor?.host?.config;
    const auth = sshField('auth_type').value;
    if (auth) return auth;
    if (cfg?.password_env) return 'password';
    if (sshField('key_path').value || cfg?.passphrase_env) return 'key';
    return sshEditor?.host?.has_secret ? 'password' : 'agent';
  }
  function updateSSHForm() {
    const auth = sshCredentialKind();
    const direct = sshField('mode').value === 'direct';
    by('ssh-key-field').hidden = by('ssh-passphrase-field').hidden = auth !== 'key';
    by('ssh-password-field').hidden = auth !== 'password';
    by('ssh-direct-url').hidden = by('ssh-direct-ca').hidden = !direct;
    sshField('password').disabled = sshField('passphrase').disabled = sshField('clear_secret').checked;
  }
  function setSSHTestResult(result) {
    sshEditor.result = result;
    sshField('trust_host_key').checked = false;
    const panel = by('ssh-test-result');
    by('ssh-trust-field').hidden = result?.host_key_status !== 'untrusted';
    panel.className = 'ssh-result';
    if (!result) {
      panel.textContent = '';
      return;
    }
    const key = [result.host_key_type, result.host_key_fingerprint].filter(Boolean).join(' · ');
    if (result.host_key_status === 'untrusted') {
      panel.classList.add('warn');
      panel.textContent = '首次连接，请核对主机指纹。\n' + key;
    } else if (result.host_key_status === 'mismatch') {
      panel.classList.add('bad');
      panel.textContent = ['主机指纹与已信任的记录不符。请先核实远端主机。', key, result.error].filter(Boolean).join('\n');
    } else if (!result.ok) {
      panel.classList.add('bad');
      panel.textContent = result.error || '连接失败。';
    } else {
      panel.classList.add('ok');
      panel.textContent = [
        '连接成功', [result.remote_os, result.remote_arch, result.remote_version].filter(Boolean).join(' · '),
        '远端工具：' + (result.remote_tools?.join('、') || '未检测到'),
        'systemd 用户服务：' + (result.systemd_user_ok ? '可用' : '不可用'), key
      ].filter(Boolean).join('\n');
    }
  }
  async function openSSHHost(host) {
    const editor = {host, entries: []};
    sshEditor = editor;
    const cfg = host?.config || {};
    sshForm.reset();
    sshForm.querySelector('details').open = false;
    for (const name of sshTextFields) sshField(name).value = cfg[name] || '';
    for (const name of sshListFields) sshField(name).value = (cfg[name] || []).join(', ');
    sshField('id').readOnly = Boolean(host);
    sshField('port').value = cfg.port || '';
    sshField('mode').value = cfg.mode || 'stdio';
    sshField('auth_type').value = host ? (cfg.auth_type || '') : 'agent';
    sshField('auto_connect').checked = host ? Boolean(cfg.auto_connect) : true;
    for (const name of ['password', 'passphrase']) sshField(name).placeholder = host?.has_secret ? '已保存凭据，留空保持不变' : '';
    by('ssh-clear-field').hidden = !host?.has_secret;
    by('ssh-import-field').hidden = true;
    by('ssh-host-title').textContent = host ? '编辑 SSH 云主机' : '添加 SSH 云主机';
    by('ssh-host-error').textContent = '';
    setSSHTestResult();
    updateSSHForm();
    showSSHDialog(sshHostModal);
    try {
      const {entries = []} = await api(sshPath + '/ssh-config');
      if (sshEditor !== editor || !entries.length) return;
      editor.entries = entries;
      by('ssh-import').replaceChildren(new Option('选择别名', ''), ...entries.map((entry, i) => new Option(entry.alias, i)));
      by('ssh-import-field').hidden = false;
    } catch (error) {
      if (sshEditor === editor && error.status === 401) sshError(error, by('ssh-host-error'));
    }
  }
  function importSSHHost() {
    const entry = sshEditor?.entries[by('ssh-import').value];
    if (!entry) return;
    sshField('ssh_config_alias').value = entry.alias;
    sshField('host').value = entry.host_name || '';
    sshField('port').value = entry.port || '';
    sshField('user').value = entry.user || '';
    sshField('key_path').value = entry.identity_files?.[0] || '';
    sshField('proxy_jump').value = entry.proxy_jump || '';
    sshField('auth_type').value = sshField('key_path').value ? 'key' : 'agent';
    setSSHTestResult();
    updateSSHForm();
  }
  function sshPayload() {
    const previous = sshEditor.host?.config || {};
    const config = {...previous};
    for (const name of sshTextFields) config[name] = sshField(name).value.trim();
    for (const name of sshListFields) config[name] = sshField(name).value.split(/[,，]/).map(value => value.trim()).filter(Boolean);
    config.port = Number(sshField('port').value) || 0;
    config.auto_connect = sshField('auto_connect').checked;
    const targetChanged = ['host', 'port', 'ssh_config_alias', 'proxy_jump'].some(name =>
      (config[name] || '') !== (previous[name] || ''));
    if (targetChanged) delete config.host_key_fingerprint;
    if (targetChanged || config.user !== (previous.user || '')) delete config.secret_ref;
    if (sshField('clear_secret').checked) {
      config.clear_secret = true;
      delete config.secret_ref;
      delete config.password_env;
      delete config.passphrase_env;
    } else if (sshCredentialKind() === 'password') {
      config.password = sshField('password').value;
    } else if (sshCredentialKind() === 'key') {
      config.passphrase = sshField('passphrase').value;
    }
    return config;
  }
  function setSSHBusy(dialog, busy) {
    dialog.toggleAttribute('data-busy', busy);
    for (const control of dialog.querySelectorAll('button')) control.disabled = busy;
  }
  async function submitSSHHost(action) {
    if (!sshEditor || sshHostModal.hasAttribute('data-busy')) return;
    const editor = sshEditor;
    const testing = action === 'test';
    const errorNote = by('ssh-host-error');
    errorNote.textContent = '';
    if (!sshField('port').reportValidity() || (!testing && !sshField('id').reportValidity())) return;
    const payload = sshPayload();
    if (!payload.host && !payload.ssh_config_alias) {
      errorNote.textContent = '请输入主机地址或 SSH 配置别名。';
      return;
    }
    if (!testing && payload.mode === 'direct' && !payload.direct_hub_url) {
      errorNote.textContent = '请输入远端可访问的 Hub URL。';
      return;
    }
    if (!testing) {
      if (editor.result?.host_key_status === 'mismatch') {
        errorNote.textContent = '请先核实主机指纹，再测试连接。';
        return;
      }
      if (editor.result?.host_key_status === 'untrusted') {
        if (!sshField('trust_host_key').checked || !editor.result.host_key_authorized || !editor.result.host_key_fingerprint) {
          errorNote.textContent = '请核对并确认主机指纹。';
          return;
        }
        payload.trust_host_key = true;
        payload.host_key_authorized = editor.result.host_key_authorized;
        payload.host_key_fingerprint = editor.result.host_key_fingerprint;
      }
      payload.connect_now = action === 'connect';
      payload.skip_connect = !payload.connect_now;
    }
    if (testing) {
      by('ssh-test-result').className = 'ssh-result';
      by('ssh-test-result').textContent = '正在测试连接…';
      by('ssh-trust-field').hidden = true;
    }
    setSSHBusy(sshHostModal, true);
    const controls = [...sshForm.querySelectorAll('input, select')].filter(control => !control.disabled);
    for (const control of controls) control.disabled = true;
    const method = !testing && editor.host ? 'PUT' : 'POST';
    const path = testing ? sshPath + '/test' : editor.host ? sshHostPath(editor.host.config.id) : sshPath;
    try {
      const result = await api(path, {method, body: JSON.stringify(payload), hubError: true, timeout: testing ? 35_000 : 145_000});
      if (sshEditor !== editor) return;
      if (testing) setSSHTestResult(result);
      else {
        closeSSHDialog(sshHostModal, true);
        stopPoll();
        void refresh(true);
      }
    } catch (error) {
      if (sshEditor === editor) {
        if (testing) setSSHTestResult(editor.result);
        sshError(error, errorNote);
      }
    } finally {
      if (sshEditor === editor) {
        for (const control of controls) control.disabled = false;
        setSSHBusy(sshHostModal, false);
      }
    }
  }

  function renderSSHSettings() {
    const lines = [
      '当前生效：' + (sshSettings.effective_binary_mirror_url || '—'),
      '凭据存储：' + (sshSettings.secret_backend || '—')
    ];
    by('ssh-settings-info').textContent = lines.join(' · ');
  }
  function openSSHSettings() {
    by('ssh-default-mirror').value = sshSettings.default_binary_mirror_url || '';
    by('ssh-settings-error').textContent = '';
    renderSSHSettings();
    showSSHDialog(sshSettingsModal);
  }
  async function saveSSHSettings(value) {
    if (sshSettingsModal.hasAttribute('data-busy')) return;
    const scope = session;
    setSSHBusy(sshSettingsModal, true);
    by('ssh-default-mirror').readOnly = true;
    by('ssh-settings-error').textContent = '';
    try {
      const settings = await api(sshPath + '/settings', {
        method: 'PUT', body: JSON.stringify({default_binary_mirror_url: value}), hubError: true
      });
      if (scope.signal.aborted) return;
      sshSettings = settings;
      by('ssh-default-mirror').value = settings.default_binary_mirror_url || '';
      renderSSHSettings();
      stopPoll();
      void refresh(true);
    } catch (error) {
      if (!scope.signal.aborted) sshError(error, by('ssh-settings-error'));
    } finally {
      if (!scope.signal.aborted) {
        by('ssh-default-mirror').readOnly = false;
        setSSHBusy(sshSettingsModal, false);
      }
    }
  }

  function openSSHRemoval(host) {
    sshRemoval = host.config.id;
    by('ssh-remove-target').textContent = '确认移除 ' + (host.config.name || sshRemoval) + '（' + sshTarget(host) + '）？';
    by('ssh-cleanup-remote').checked = false;
    by('ssh-remove-error').textContent = '';
    showSSHDialog(sshRemoveModal);
  }
  async function removeSSHHost() {
    if (!sshRemoval || sshRemoveModal.hasAttribute('data-busy')) return;
    const scope = session;
    const id = sshRemoval;
    const cleanup = by('ssh-cleanup-remote').checked;
    setSSHBusy(sshRemoveModal, true);
    by('ssh-cleanup-remote').disabled = true;
    by('ssh-remove-error').textContent = '';
    try {
      await request(sshHostPath(id) + '?cleanup_remote=' + cleanup, {method: 'DELETE', hubError: true, timeout: 145_000});
      if (scope.signal.aborted) return;
      closeSSHDialog(sshRemoveModal, true);
      stopPoll();
      void refresh(true);
    } catch (error) {
      if (!scope.signal.aborted) sshError(error, by('ssh-remove-error'));
    } finally {
      if (!scope.signal.aborted && sshRemoval === id) {
        by('ssh-cleanup-remote').disabled = false;
        setSSHBusy(sshRemoveModal, false);
      }
    }
  }
  function renderSSHLog() {
    const host = sshHosts.find(host => host.config.id === sshLogID);
    if (!host) return;
    const lines = (host.recent_stderr || []).join('\n');
    by('ssh-log-target').textContent = (host.config.name || sshLogID) + ' · ' + sshTarget(host);
    by('ssh-log-error').textContent = host.last_error || '';
    by('ssh-log-note').hidden = !host.deploy_note;
    by('ssh-log-note').textContent = host.deploy_note || '';
    const output = lines || '暂无 SSH 输出。';
    if (by('ssh-log-output').textContent !== output) by('ssh-log-output').textContent = output;
    by('ssh-log-copy').disabled = !lines && !host.last_error && !host.deploy_note;
  }
  function openSSHLog(id) {
    sshLogID = id;
    renderSSHLog();
    showSSHDialog(sshLogModal);
  }
  function showSSHDialog(dialog) {
    sshDialogTriggers.set(dialog, document.activeElement);
    dialog.showModal();
  }
  function closeSSHDialog(dialog, force = false) {
    if (!force && dialog.hasAttribute('data-busy')) return;
    const trigger = sshDialogTriggers.get(dialog);
    sshDialogTriggers.delete(dialog);
    dialog.close();
    setSSHBusy(dialog, false);
    if (dialog === sshHostModal) {
      sshEditor = undefined;
      sshForm.reset();
      for (const control of sshForm.querySelectorAll('input, select')) control.disabled = false;
      by('ssh-import').replaceChildren();
    } else if (dialog === sshRemoveModal) {
      sshRemoval = undefined;
      by('ssh-cleanup-remote').disabled = false;
    } else if (dialog === sshLogModal) {
      sshLogID = undefined;
      resetCopy(by('ssh-log-copy'));
      for (const id of ['ssh-log-target', 'ssh-log-error', 'ssh-log-note', 'ssh-log-output', 'ssh-log-feedback']) by(id).textContent = '';
    } else {
      by('ssh-default-mirror').readOnly = false;
    }
    if (trigger && token) {
      const current = trigger.isConnected ? trigger : findFocus(by('node-info'), trigger.dataset.focusKey);
      (current || by('open-ssh-host')).focus({preventScroll: true});
    }
  }

