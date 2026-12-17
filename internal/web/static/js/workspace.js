  let deviceFilter = 'all';
  let inspectedNode;
  let pauseTarget;
  let pairTimer;
  let pairVisit;
  let activeHealth = [];

  // Jobs older than the recent history page may still be running.
  function dashboardJobs() {
    const seen = new Set(jobs.map(job => job.job_id));
    return jobs.concat(activeHealth.filter(job => !seen.has(job.job_id)));
  }
  function showSection(showJobs, focus = true) {
    if (!showJobs && detail?.docked) closeDrawer();
    by('devices-section').hidden = showJobs;
    by('jobs-section').hidden = !showJobs;
    by(showJobs ? 'nav-devices' : 'nav-jobs').removeAttribute('aria-current');
    by(showJobs ? 'nav-jobs' : 'nav-devices').setAttribute('aria-current', 'page');
    if (focus) {
      by(showJobs ? 'jobs-title' : 'nodes-title').focus({preventScroll: true});
      by('workbench').scrollIntoView({block: 'start'});
    }
  }
  function clearDeviceFilters() {
    deviceFilter = 'all';
    by('device-search').value = '';
    if (status) renderStatus();
  }
  function setDeviceView(list) {
    by('nodes').classList.toggle('as-list', list);
    by('list-view').setAttribute('aria-pressed', list);
    by('grid-view').setAttribute('aria-pressed', !list);
  }
  function requestPause(node) {
    if (!status || pausePending) return;
    if (node ? node.paused : status.global_paused) {
      void setPause(false, node?.node_id);
      return;
    }
    pauseTarget = node?.node_id;
    const scope = node ? (node.name || node.node_id) : '所有设备';
    by('confirm-pause-title').textContent = '暂停' + (node ? '设备接单' : '全部接单') + '？';
    by('pause-impact').textContent = scope + '将停止接收新任务。正在执行的图形和插件任务会收到取消请求，其他任务会继续。';
    const affected = activeHealth.filter(job => job.cancel_on_pause && (!node || job.node_id === node.node_id));
    if (affected.length) by('pause-impact').textContent += ' 当前涉及 ' + affected.map(jobTitle).join('、') + '。';
    by('confirm-pause').showModal();
  }

  function clearPair() {
    pairVisit = undefined;
    resetCopy(by('pair-copy'));
    clearInterval(pairTimer);
    by('pair-data').hidden = by('pair-copy').hidden = true;
    by('pair-code').textContent = by('pair-message').textContent = '';
    by('pair-role').disabled = by('pair-create').disabled = false;
    by('pair-create').textContent = '生成配对码';
    by('pair-hint').textContent = by('pair-role').value === 'admin'
      ? '控制端可管理所有设备、派发任务和生成配对码。请只与可信的管理员分享。'
      : '在另一台电脑选择「作为副机」。生成新码会替换已有配对码。';
  }
  async function generatePair() {
    clearPair();
    const visit = pairVisit = {};
    by('pair-create').disabled = by('pair-role').disabled = true;
    by('pair-create').textContent = '正在生成…';
    const scope = by('pair-role').value;
    try {
      const pair = await api('/api/pair/create', postJSON({scope}));
      if (pairVisit !== visit) return;
      const expiry = Date.parse(pair.expires_at);
      if (pair.scope !== scope || !/^\d{6}$/.test(pair.code) || !Number.isFinite(expiry)) throw new Error();
      by('pair-code').textContent = pair.code;
      by('pair-address').textContent = /^(localhost|127\.|\[::1\]|0\.0\.0\.0)/i.test(location.hostname)
        ? '当前地址仅限本机使用。请在另一台电脑搜索主机，或填写主机的局域网地址。' : location.origin;
      by('pair-data').hidden = by('pair-copy').hidden = false;
      const tick = () => {
        const seconds = Math.ceil((expiry - Date.now()) / 1000);
        if (seconds <= 0) {
          clearPair();
          by('pair-message').textContent = '配对码已过期，请重新生成。';
        } else {
          by('pair-time').textContent = '剩余 ' + Math.floor(seconds / 60) + ':' + String(seconds % 60).padStart(2, '0');
        }
      };
      pairTimer = setInterval(tick, 1000);
      tick();
    } catch (error) {
      if (pairVisit === visit) report(error, by('pair-message'), '主机不支持配对。');
    } finally {
      if (pairVisit === visit) {
        by('pair-create').disabled = by('pair-role').disabled = false;
        by('pair-create').textContent = by('pair-data').hidden ? '重新生成' : '生成新码';
      }
    }
  }
  function resetWorkspace() {
    for (const id of ['node-detail', 'cluster-menu', 'confirm-pause', 'device-add']) by(id).close();
    clearPair();
    activeHealth = [];
    inspectedNode = pauseTarget = undefined;
    by('node-info').replaceChildren();
    by('node-message').textContent = '';
    clearDeviceFilters();
    showSection(false, false);
  }

  bindPanelClose(by('node-detail'), () => findFocus(by('nodes'), 'device:' + inspectedNode) || by('nodes-title'), () => {
    by('node-info').replaceChildren();
    by('node-message').textContent = '';
  });
  bindPanelClose(by('cluster-menu'), by('cluster-more'));
  bindPanelClose(by('device-add'), by('add-device'), clearPair);
  bindPanelClose(by('confirm-pause'), () => by('node-detail').open
    ? findFocus(by('node-info'), 'pause:' + pauseTarget) : by('pause-all'));
  by('nav-devices').addEventListener('click', () => showSection(false));
  by('nav-jobs').addEventListener('click', () => showSection(true));
  document.addEventListener('keydown', event => {
    if (event.key === 'Escape' && detail?.docked && !event.isComposing && !document.querySelector('dialog:modal')) {
      event.preventDefault();
      closeDrawer();
    }
  });
  by('running-jobs').addEventListener('click', () => viewNodeJobs('', true));
  by('device-search').addEventListener('input', renderStatus);
  by('device-filters').addEventListener('click', event => {
    const filter = event.target.closest('button');
    if (!filter) return;
    deviceFilter = filter.dataset.state;
    renderStatus();
  });
  by('grid-view').addEventListener('click', () => setDeviceView(false));
  by('list-view').addEventListener('click', () => setDeviceView(true));
  by('add-device').addEventListener('click', () => {
    by('pair-role').value = 'worker';
    clearPair();
    by('device-add').showModal();
  });
  by('pair-role').addEventListener('change', clearPair);
  by('pair-create').addEventListener('click', generatePair);
  by('pair-copy').addEventListener('click', event => void copyText(event.currentTarget, by('pair-code').textContent, by('pair-message')));
  by('cluster-more').addEventListener('click', () => by('cluster-menu').showModal());
  by('pause-dismiss').addEventListener('click', () => by('confirm-pause').close());
  by('pause-confirm').addEventListener('click', () => {
    by('confirm-pause').close();
    by('cluster-menu').close();
    void setPause(true, pauseTarget);
  });
  by('resume-all').addEventListener('click', () => void setPause(false));
