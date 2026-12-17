'use strict';
const $ = id => document.getElementById(id);
const titles = {nodes:'集群设备', jobs:'任务记录', alerts:'运行告警', account:'管理'};
const roles = {viewer:'只读查看', operator:'操作员', admin:'管理员'};
const states = {running:'运行中', dispatched:'待执行', cancelling:'取消中', cancelled:'已取消', failed:'失败', succeeded:'已完成', skipped:'已跳过'};
const paths = {bridge:'中继', direct:'直连', lan:'局域网', ssh:'SSH'};
const icons = {
  refresh:'M20 6v5h-5 M4 18v-5h5 M20 11a8 8 0 0 0-15-3 M4 13a8 8 0 0 0 15 3',
  devices:'M3 4h18v13H3z M12 17v4 M8 21h8',
  jobs:'M4 3h16v18H4z M8 8h8 M8 12h8 M8 16h5',
  bell:'M5 10a7 7 0 0 1 14 0v4l2 3H3l2-3z M10 20q2 2 4 0',
  settings:'M3 7h4m4 0h10M3 17h10m4 0h4M7 7a2 2 0 1 0 4 0 2 2 0 1 0-4 0 M13 17a2 2 0 1 0 4 0 2 2 0 1 0-4 0',
  close:'M5 5l14 14M5 19L19 5', add:'M5 12h14M12 5v14'
};
for (const button of document.querySelectorAll('[data-icon]')) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg','svg');
  const path = document.createElementNS(svg.namespaceURI,'path');
  path.setAttribute('d',icons[button.dataset.icon]);
  svg.setAttribute('viewBox','0 0 24 24');
  svg.setAttribute('aria-hidden','true');
  svg.append(path);
  button.prepend(svg);
}

const nav = document.querySelector('nav');
const sheet = $('sheet');
const content = $('content');
const list = $('list');
const limit = 15;
let tab = 'nodes', hub, region = '', alerts = [], page = 0, jobs = [], total = 0;
let logStream, timer, version = 0, writing = false, offline = false;
const nodeLabel = id => hub?.nodes?.find(n => n.node_id === id)?.name || id;
const admin = () => hub?.access?.scope === 'admin';
const allowed = id => admin() || (hub.access.scope === 'operator' && (hub.access.target === '*' || hub.access.target === id));
const canRun = n => n.online && !n.paused && !n.draining && allowed(n.node_id);
const date = ts => new Date(ts).toLocaleString('zh-CN',{month:'numeric',day:'numeric',hour:'2-digit',minute:'2-digit',hour12:false});
function el(name, text, cls) {
  const x = document.createElement(name);
  if (text != null) x.textContent = text;
  if (cls) x.className = cls;
  return x;
}
function group(cls, ...children) {
  const x = el('div',null,cls);
  x.append(...children);
  return x;
}
const line = (...children) => group('line',...children);
const tag = (text,status='') => el('span',text,'tag '+status);
const hint = text => el('p',text,'note');
function action(label, fn, cls, disable=false) {
  const button=el('button', label, cls);
  button.type='button';
  button.disabled=disable;
  button.onclick=fn;
  return button;
}
function notify(text, target='notice') {
  $(target).textContent=text;
  $(target).hidden=!text;
}
function endLogs() {
  logStream?.close();
  logStream=null;
}
function reset() {
  version++;
  clearTimeout(timer);
  sheet.close();
  endLogs();
  content.replaceChildren();
  list.replaceChildren();
  $('job-node').replaceChildren();
  $('job-state').value='';
  alerts=[]; jobs=[]; hub=null; tab='nodes'; page=0;
  $('workspace').hidden=nav.hidden=$('refresh').hidden=true;
  $('login').hidden=false;
  $('connect').disabled=false;
  $('connect').textContent='连接';
  $('invite').value='';
  window.scrollTo(0,0);
}
async function api(path,data) {
  const res=await fetch('api/'+path,{
    method:data===undefined?'GET':'POST', credentials:'same-origin',cache:'no-store',
    headers:{'X-Banyan-Mobile':'1','Content-Type':'application/json'},
    body:data===undefined?undefined:JSON.stringify(data),
    signal:AbortSignal.timeout(15000),redirect:'error'
  });
  if (res.status===401 && path!=='claim') {
    const wasConnected=!!hub;
    reset();
    if (wasConnected) notify('连接已过期或已被吊销，请重新获取邀请。');
    throw new Error('unauthorized');
  }
  if (!res.ok) {
    const errors={400:'请检查输入内容。',403:'当前设备没有此权限。',404:'找不到记录，请刷新。',409:'没有符合条件的设备，请检查接单和维护状态。',429:'请求过多，请稍后再试。'};
    throw new Error(path==='claim'?'邀请已过期、已使用或无效。':errors[res.status] || '操作未完成，请刷新确认。');
  }
  if (path==='status') region=res.headers.get('X-Banyan-Region') || '';
  if (path.startsWith('jobs?')) total=Number(res.headers.get('X-Total-Count'))||0;
  return res.status===204?null:res.json();
}
function schedule(ms=8000) {
  clearTimeout(timer);
  if (!document.hidden && hub) timer=setTimeout(refresh,ms);
}
async function refresh() {
  if (document.hidden) return;
  const rev=++version;
  clearTimeout(timer);
  $('refresh').disabled=true;
  try {
    const status=await api('status');
    if (version!==rev) return;
    hub=status;
    const params=new URLSearchParams({offset:page*limit,limit});
    if ($('job-state').value) params.set('status',$('job-state').value);
    if ($('job-node').value) params.set('node_id',$('job-node').value);
    const [watch,records]=await Promise.all([api('watchdog'),tab==='jobs'?api('jobs?'+params):null]);
    if (version!==rev) return;
    alerts=watch.alerts||[];
    if (records) jobs=records;
    offline=false;
    $('login').hidden=true;
    $('workspace').hidden=nav.hidden=$('refresh').hidden=false;
    notify('');
    render();
    schedule();
  } catch(error) {
    if (version!==rev || error.message==='unauthorized') return;
    offline=true;
    notify('无法连接主机，当前数据可能已过期。请检查网络后刷新。');
    if (hub) render();
    $('refresh').hidden=false;
    schedule(5000);
  } finally {
    $('refresh').disabled=false;
  }
}
async function write(path,body,after) {
  if (writing || offline) return;
  writing=true;
  notify('',sheet.open?'sheet-error':'notice');
  try {
    const value=await api(path,body);
    sheet.close();
    if (after) after(value);
    if (hub) await refresh();
  } catch(e) {
    if (e.message!=='unauthorized') notify(e.name==='Error'?e.message:'连接中断，请刷新确认结果，避免重复提交。',sheet.open?'sheet-error':'notice');
  } finally { writing=false; }
}
function show(title,...items) {
  endLogs();
  $('heading').textContent=title;
  notify('','sheet-error');
  content.replaceChildren(...items);
  if (!sheet.open) sheet.showModal();
  sheet.scrollTop=0;
}
$('close').onclick=()=>sheet.close();
sheet.onclose=()=>{ if(!sheet.open){endLogs();content.replaceChildren();} };
$('refresh').onclick=refresh;

function meter(label,percent) {
  const p=el('progress');
  p.max=100; p.value=Math.min(100,Math.max(0,percent||0));
  p.setAttribute('aria-label',label);
  return group('',line(label,Number.isFinite(percent)?Math.round(percent)+'%':'—'),p);
}
function controls(id,draining,paused) {
  const target=id?nodeLabel(id):'整个集群';
  const run=(op,prompt)=>{
    if (confirm(target+'：'+prompt)) write('maintenance',{action:op,node_id:id});
  };
  return group('actions',
    action(draining?'退出维护':'进入维护',()=>run(draining?'resume':'drain',draining?'退出维护，允许后续派发？':'停止接单，等待现有任务完成？'),'',offline),
    action(paused?'恢复派发':'暂停派发',()=>{
      if (confirm(target+(paused?'：恢复派发？':'：暂停派发并取消图形和插件任务？'))) write('kill-switch',{paused:!paused,node_id:id});
    },'',offline || (!!id && hub.global_paused)),
    action('紧急停止',()=>run('stop','暂停派发并取消所有未完成任务？'),'danger',offline));
}
function nodeCard(n) {
  const m=n.metrics||{}, net=n.network||{};
  const state=!n.online?'离线':n.draining?n.drained?'可维护':'排空中':n.paused?'已暂停':'在线';
  const card=group('box',line(el('strong',nodeLabel(n.node_id)),tag(state,!n.online?'':state==='在线'?'ok':'warn')),
    hint([n.os,n.arch,net.region || paths[net.path],net.rtt_ms?net.rtt_ms.toFixed(1)+' ms':''].filter(Boolean).join(' · ')));
  if (n.online) card.append(group('bars',meter('CPU',m.cpu_percent),meter('内存',100*m.mem_used_mb/m.mem_total_mb)));
  const buttons=group('actions',action('查看任务 · '+(m.active_jobs||0),()=>{
    $('job-node').value=n.node_id; $('job-state').value=''; navigate('jobs');
  }));
  buttons.append(action('设备详情',()=>{
    const rates=[net.to_worker_bps,net.to_hub_bps].map(v=>v?(v/1048576).toFixed(2)+' MiB/s':'暂无');
    show(nodeLabel(n.node_id),hint(n.node_id),
      group('box',line('接单状态',state),line('下行 / 上行',rates.join(' / ')),
      line('10 分钟内重连',String(net.reconnects_10m||0)),hint((n.capabilities||[]).join(' · ')||'暂未上报能力')));
    if (canRun(n)) content.append(action('派发命令',()=>runForm(n.node_id),'primary',offline));
    if (admin()) content.append(controls(n.node_id,n.node_drain,n.paused));
  }));
  card.append(buttons);
  return card;
}
function jobName(j) {return j.session?.title || (j.request?.command==='auto'?'Shell 命令':j.request?.command) || j.request?.kind || j.job_id;}
const stateTag = j=>tag(states[j.status]||j.status,j.status==='failed'?'bad':j.status==='succeeded'?'ok':j.status==='running'?'warn':'');
function jobCard(j) {
  const row=action('',()=>openJob(j),'box');
  row.append(line(el('strong',jobName(j)),stateTag(j)),hint(nodeLabel(j.node_id)+' · '+date(j.created_at)));
  if (j.summary) row.append(el('div',j.summary,'truncate note'));
  return row;
}
function openJob(j) {
  const summary=hint(j.summary || '等待任务输出');
  const header=line(hint(nodeLabel(j.node_id)),stateTag(j));
  const logs=el('pre','等待日志…');
  show(jobName(j),header,hint(j.job_id),summary,logs);
  const cancel=action('取消任务',()=>{
    if (confirm('取消 '+jobName(j)+'？')) write('jobs/'+j.job_id+'/cancel',{});
  },'danger',offline);
  if (allowed(j.node_id) && ['running','dispatched'].includes(j.status)) content.append(cancel);
  const stream=new EventSource('api/jobs/'+j.job_id+'/stream');
  logStream=stream;
  let tail='', last=0;
  stream.addEventListener('log',e=>{
    const chunk=JSON.parse(e.data);
    if (chunk.seq && chunk.seq<=last) return;
    last=chunk.seq||last;
    tail=(tail+chunk.chunk).slice(-48000);
    const follow=logs.scrollHeight-logs.scrollTop-logs.clientHeight<40;
    logs.textContent=tail;
    if (follow) logs.scrollTop=logs.scrollHeight;
  });
  for (const kind of ['status','done']) stream.addEventListener(kind,e=>{
    const job=JSON.parse(e.data);
    header.lastChild.replaceWith(stateTag(job));
    if (job.summary) summary.textContent=job.summary;
    if (kind==='done') {
      cancel.remove(); stream.close();
      if (!tail) logs.textContent='没有可回放的日志';
      if (!job.summary) summary.textContent='任务已结束';
      schedule(500);
    }
  });
  stream.onerror=()=>{if (logStream===stream) notify('日志流已断开，可关闭后重新查看。','sheet-error');};
}
function runForm(preferred) {
  const options=hub.nodes.filter(canRun);
  if (!options.length) { notify('当前没有可接单的授权设备。');return; }
  const form=el('form');
  const node=el('select');
  for (const n of options) node.add(new Option(nodeLabel(n.node_id),n.node_id));
  if (preferred) node.value=preferred;
  const command=el('textarea');command.rows=4;command.required=true;command.placeholder='例如 go version';
  command.autocapitalize='off';command.spellcheck=false;
  const timeout=el('input'); timeout.type='number';timeout.min=1;timeout.max=86400;timeout.value='300';
  for (const [label,input] of [['执行设备',node],['Shell 命令',command],['超时（秒）',timeout]]) {
    const l=el('label',label);l.append(input);form.append(l);
  }
  form.append(el('button','确认派发','primary'));
  form.onsubmit=e=>{
    e.preventDefault();
    const cmd=command.value.trim();
    if (!cmd || writing || !confirm('在 '+nodeLabel(node.value)+' 上执行以下命令？\n'+cmd)) return;
    write('jobs/run',{command:cmd,shell:'auto',timeout_sec:Number(timeout.value),selector:{target_node:node.value}},job=>{
      $('job-state').value=$('job-node').value='';
      tab='jobs';page=0;openJob(job);
    });
  };
  show('派发命令',form);
}
$('run').onclick=()=>runForm();
function renderAccount() {
  list.append(group('box',line('权限',roles[hub.access.scope]),hint(hub.access.target?'可操作节点 '+hub.access.target:'当前手机会话'),
    line('连接',region || '直连'),line('有效期至',date(hub.access.mobile_until*1000))));
  if (admin()) list.append(group('box',el('strong','集群操作'),controls('',hub.global_drain,hub.global_paused)));
  for (const r of hub.bridge_regions||[]) {
    list.append(group('box',line(el('strong',r.name),tag(r.ready?'中继就绪':'重连中',r.ready?'ok':'warn')),
      hint(['优先级 '+(r.priority??0), r.handshake_ms?'握手 '+r.handshake_ms+' ms':'',r.mobile_ready?'手机入口就绪':''].filter(Boolean).join(' · '))));
  }
  list.append(action('退出并撤销本机授权',()=>{
    if (confirm('退出后需要重新获取手机邀请。继续？')) write('logout',{},reset);
  },'danger',offline));
}
function render() {
  $('hub').textContent=hub.hub_name||'Banyan';
  $('health').textContent=offline?'已断开':hub.global_paused?'暂停中':hub.global_drain?hub.drained?'可维护':'排空中':'已连接';
  const online=hub.nodes.filter(n=>n.online);
  $('online').textContent=online.length+' / '+hub.nodes.length;
  $('running').textContent=online.reduce((n,x)=>n+x.metrics.active_jobs,0);
  $('unread').textContent=alerts.filter(a=>!a.acknowledged).length;
  $('title').textContent=titles[tab];
  $('run').hidden=tab!=='nodes'||hub.access.scope==='viewer';
  $('run').disabled=offline||!hub.nodes.some(canRun);
  $('filter').hidden=tab!=='jobs';
  $('pages').hidden=tab!=='jobs'||(!page && total<=limit);
  $('prev').disabled=!page;
  $('next').disabled=(page+1)*limit>=total;
  $('page').textContent='第 '+(page+1)+' 页 · 共 '+total+' 项';
  for (const b of nav.children) {
    if (b.dataset.tab===tab) b.setAttribute('aria-current','page');
    else b.removeAttribute('aria-current');
  }
  const select=$('job-node'), filter=select.value;
  if (document.activeElement!==select) {
    select.replaceChildren(new Option('全部设备',''));
    for (const n of hub.nodes) select.add(new Option(nodeLabel(n.node_id),n.node_id));
    select.value=filter;
  }
  list.replaceChildren();
  if (tab==='nodes') list.append(...hub.nodes.map(nodeCard));
  if (tab==='jobs') list.append(...jobs.map(jobCard));
  if (tab==='alerts') for (const a of alerts) {
    const row=group('box',line(el('strong',nodeLabel(a.node_id)),tag(a.acknowledged?'已确认':'待处理',a.acknowledged?'':'warn')),
      hint(date(a.detected_at)),el('p',a.detail));
    if (admin()&&!a.acknowledged) row.append(action('确认告警',()=>write('watchdog/alerts/'+encodeURIComponent(a.alert_id)+'/ack',{action:'ack'}),'',offline));
    list.append(row);
  }
  if (tab==='account') renderAccount();
  if (!list.childElementCount) list.append(el('p',({nodes:'暂无设备。副机接入后会显示在这里。',jobs:'未找到符合条件的任务。',alerts:'暂无告警。'})[tab],'box'));
  if (!offline) $('stamp').textContent='更新于 '+new Date().toLocaleTimeString('zh-CN',{hour12:false});
}
function navigate(to) {
  tab=to; page=0; window.scrollTo(0,0);
  if (to==='jobs') jobs=[];
  render();refresh();
}
for (const b of nav.children) b.onclick=()=>navigate(b.dataset.tab);
$('prev').onclick=()=>{page--;refresh();};
$('next').onclick=()=>{page++;refresh();};
$('job-state').onchange=$('job-node').onchange=()=>{page=0;refresh();};
$('pair').onsubmit=async event=>{
  event.preventDefault();
  const raw=$('invite').value.trim();
  let value;
  try {
    const u=new URL(raw);
    if (u.origin!==location.origin || u.pathname!=='/mobile/') throw new Error();
    value=new URLSearchParams(u.hash.slice(1)).get('join');
    if (!value) throw new Error();
  } catch {notify('请粘贴当前主机的手机邀请链接。');return;}
  $('connect').disabled=true;
  try {
    await api('claim',{invite:value});
    $('invite').value='';
    await refresh();
  } catch(e) {notify(e.name==='Error'?e.message:'暂时无法连接主机，请稍后再试。');}
  finally {$('connect').disabled=false;}
};
window.addEventListener('online',refresh);
document.addEventListener('visibilitychange',()=>{
  if (document.hidden) {
    version++;
    clearTimeout(timer);
    if (logStream) {endLogs();sheet.close();}
  }
  else if (!$('invite').value) refresh();
});
window.addEventListener('pageshow',e=>{if(e.persisted){reset();refresh();}});
if (location.hash.startsWith('#join=')) {
  $('invite').value=location.href;
  history.replaceState(null,'',location.pathname);
  $('login-help').textContent='请确认邀请来自可信主机，再连接此手机。';
} else refresh();
if ('serviceWorker' in navigator) navigator.serviceWorker.register('./sw.js').catch(()=>{});
