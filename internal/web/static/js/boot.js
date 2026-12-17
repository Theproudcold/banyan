  bindPanelClose(watchdogDrawer, by('open-watchdog'));
  bindPanelClose(workflowDrawer, () => {
    const opener = workflowOpener;
    workflowOpener = undefined;
    return (opener && findFocus(opener.root, opener.key)) ||
      (routerDrawer.open ? routerDrawer.querySelector('[data-close-panel]') : by('show-workflows'));
  }, () => {
    stopPanelRead('workflow-detail');
    workflowDetail = undefined;
  });
  bindPanelClose(routerDrawer, by('open-router'), () => {
    stopPanelRead('router');
    closeRouterThread();
  });
  bindPanelClose(tokenModal, by('open-tokens'), () => {
    stopPanelRead('tokens');
    tokenVisit = undefined;
    clearIssuedToken();
  });
  by('open-watchdog').addEventListener('click', () => {
    watchdogDrawer.showModal();
    void loadWatchdog();
  });
  by('watchdog-scan').addEventListener('click', () => void scanWatchdog());
  by('show-jobs').addEventListener('click', () => selectJobView(false));
  by('show-workflows').addEventListener('click', () => selectJobView(true));
  by('open-router').addEventListener('click', () => {
    routerDrawer.showModal();
    refreshRouter();
  });
  by('show-threads').addEventListener('click', () => selectRouterView(false));
  by('show-triggers').addEventListener('click', () => selectRouterView(true));
  by('close-router-thread').addEventListener('click', () => closeRouterThread(true));
  by('trigger-form').addEventListener('submit', event => {
    event.preventDefault();
    void sendTestTrigger(event.currentTarget);
  });
  by('open-tokens').addEventListener('click', () => {
    tokenVisit = {};
    by('invite-hub').value = location.origin;
    by('invite-type').value = 'device';
    by('invite-mobile').disabled = !status?.mobile_url;
    by('invite-mobile').textContent = status?.mobile_url ? '手机浏览器' : '手机浏览器（需先配置 HTTPS）';
    by('invite-role').value = 'worker';
    updateInviteType();
    by('host-fingerprint').textContent = '主机指纹 ' + (status?.hub_pin || '—');
    by('token-hub-url').value = by('hub-url').value.trim() || location.origin;
    by('token-error').textContent = by('token-feedback').textContent = '';
    tokenModal.showModal();
    void loadTokens();
  });
  by('invite-form').addEventListener('submit', event => {event.preventDefault(); void issueInvite();});
  by('invite-form').addEventListener('input', updateInviteType);
  by('copy-invite').addEventListener('click', event => void copyText(event.currentTarget, inviteLink, by('invite-feedback')));
  by('drain-all').addEventListener('click', () => void setPause(null, '', status?.global_drain ? 'resume' : 'drain'));
  by('stop-all').addEventListener('click', () => void setPause(null, '', 'stop'));
  by('token-form').addEventListener('submit', event => {
    event.preventDefault();
    void issueToken(event.currentTarget);
  });
  by('copy-worker-token').addEventListener('click', event => {
    void copyText(event.currentTarget, by('token-value').textContent, by('token-copy-status'));
  });
  by('copy-worker-init').addEventListener('click', event => {
    if (!by('token-hub-url').reportValidity()) return;
    void copyText(event.currentTarget, workerInitCommand(), by('token-copy-status'));
  });

  by('unlock').addEventListener('submit', event => {
    event.preventDefault();
    void unlock(by('token').value.trim());
  });
  by('show-token').addEventListener('click', () => passwordVisible(by('token').type === 'password'));
  by('lock').addEventListener('click', () => lock());
  by('pause-all').addEventListener('click', () => {
    if (status?.global_paused) by('cluster-menu').close();
    requestPause();
  });
  by('refresh').addEventListener('click', () => {
    by('cluster-menu').close();
    void refresh(true);
  });
  by('open-ssh-host').addEventListener('click', () => void openSSHHost());
  by('open-ssh-settings').addEventListener('click', openSSHSettings);
  for (const dialog of sshDialogs) {
    const close = () => closeSSHDialog(dialog);
    dismissible(dialog, close);
    for (const control of dialog.querySelectorAll('[data-close-ssh]')) control.addEventListener('click', close);
  }
  by('ssh-import').addEventListener('change', importSSHHost);
  sshForm.addEventListener('input', event => {
    if (['host', 'port', 'user', 'ssh_config_alias', 'auth_type', 'key_path', 'proxy_jump', 'password',
      'passphrase', 'clear_secret'].includes(event.target.name)) setSSHTestResult();
    updateSSHForm();
  });
  by('ssh-test').addEventListener('click', () => void submitSSHHost('test'));
  sshForm.addEventListener('submit', event => {
    event.preventDefault();
    void submitSSHHost(event.submitter?.id === 'ssh-save-connect' ? 'connect' : 'save');
  });
  by('ssh-settings-form').addEventListener('submit', event => {
    event.preventDefault();
    void saveSSHSettings(by('ssh-default-mirror').value.trim());
  });
  by('ssh-settings-reset').addEventListener('click', () => void saveSSHSettings(''));
  by('ssh-remove-form').addEventListener('submit', event => {
    event.preventDefault();
    void removeSSHHost();
  });
  by('ssh-log-copy').addEventListener('click', event => {
    const host = sshHosts.find(host => host.config.id === sshLogID);
    if (!host) return;
    const output = [host.last_error, host.deploy_note, ...(host.recent_stderr || [])].filter(Boolean).join('\n');
    if (output) void copyText(event.currentTarget, output, by('ssh-log-feedback'));
  });
  by('job-search').addEventListener('input', renderJobs);
  by('job-node-filter').addEventListener('change', renderJobs);
  by('job-status-filter').addEventListener('click', event => {
    const filter = event.target.closest('button')?.dataset.filter;
    if (!filter) return;
    statusFilter = filter;
    updateFilters();
    renderJobs();
  });
  by('close-drawer').addEventListener('click', closeDrawer);
  dismissible(drawer, closeDrawer);
  for (const tab of tabs) tab.addEventListener('click', () => { if (detail) selectTab(detail, tab.id.slice(4)); });
  by('drawer-tabs').addEventListener('keydown', event => {
    if (!detail) return;
    const visible = tabs.filter(tab => !tab.hidden);
    const index = visible.indexOf(event.target);
    if (index < 0) return;
    let next;
    switch (event.key) {
      case 'ArrowLeft': next = visible[(index + visible.length - 1) % visible.length]; break;
      case 'ArrowRight': next = visible[(index + 1) % visible.length]; break;
      case 'Home': next = visible[0]; break;
      case 'End': next = visible[visible.length - 1]; break;
      default: return;
    }
    event.preventDefault();
    selectTab(detail, next.id.slice(4));
    next.focus();
  });
  by('detail-cancel').addEventListener('click', () => { if (detail) void cancelJob(detail.job); });
  by('copy-id').addEventListener('click', event => {
    if (detail) void copyText(event.currentTarget, detail.job.job_id, by('id-feedback'));
  });
  by('stop-live').addEventListener('click', () => { if (detail) stopLive(detail); });
  by('restart-live').addEventListener('click', () => {
    if (!detail) return;
    void startLive(detail);
    by('stop-live').focus();
  });
  by('auto-scroll').addEventListener('change', event => { if (event.target.checked) scrollLive(); });
  by('image-picker').addEventListener('change', event => { if (detail) void readImage(detail, event.target.value); });
  by('image-preview').addEventListener('error', event => {
    if (!detail || event.currentTarget.getAttribute('src') !== detail.imageURL) return;
    event.currentTarget.hidden = true;
    by('image-note').textContent = '当前格式无法预览，可下载查看。';
  });
  by('open-connect').addEventListener('click', () => {
    selectTemplate(templateIndex);
    connectModal.showModal();
  });
  by('close-connect').addEventListener('click', closeConnect);
  dismissible(connectModal, closeConnect);
  by('hub-url').addEventListener('input', () => selectTemplate(templateIndex));
  for (const [index, control] of [...by('connect-options').querySelectorAll('button')].entries()) {
    control.addEventListener('click', () => selectTemplate(index));
  }
  by('copy-config').addEventListener('click', event => {
    if (token) void copyText(event.currentTarget, snippet(templateIndex, token), by('copy-status'));
  });
  by('hub-url').value = location.origin;
  by('gate-host').textContent = location.host;
  by('connection-host').textContent = by('connection-host').title = location.host;
  if (initialToken) {
    void unlock(initialToken);
    initialToken = '';
  }
  setInterval(refresh, 3500);
  setInterval(() => {
    if (token && !unlocking) void loadWatchdog(true);
  }, 10_000);
