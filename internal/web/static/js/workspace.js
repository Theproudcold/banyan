  let deviceFilter = 'all';
  let inspectedNode;
  let pauseTarget;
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
  function resetWorkspace() {
    for (const id of ['node-detail', 'cluster-menu', 'confirm-pause']) by(id).close();
    activeHealth = [];
    inspectedNode = pauseTarget = undefined;
    by('node-info').replaceChildren();
    by('node-message').textContent = '';
    by('cluster-error').textContent = '';
    clearDeviceFilters();
    showSection(false, false);
  }

  bindPanelClose(by('node-detail'), () => findFocus(by('nodes'), 'device:' + inspectedNode) || by('nodes-title'), () => {
    by('node-info').replaceChildren();
    by('node-message').textContent = '';
  });
  bindPanelClose(by('cluster-menu'), by('cluster-more'), () => {
    by('cluster-error').textContent = '';
  });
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
  by('cluster-more').addEventListener('click', () => by('cluster-menu').showModal());
  by('pause-dismiss').addEventListener('click', () => by('confirm-pause').close());
  by('pause-confirm').addEventListener('click', () => {
    by('confirm-pause').close();
    by('cluster-menu').close();
    void setPause(true, pauseTarget);
  });
  by('resume-all').addEventListener('click', () => void setPause(false));
