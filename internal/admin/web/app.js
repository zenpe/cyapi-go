'use strict';
(() => {
  const $ = id => document.getElementById(id);
  const base = location.pathname.replace(/\/admin\/source-management\/?$/, '');
  const sessionKey = `cyapi.admin.token:${base || '/'}`;
  const themeKey = 'cyapi.admin.theme';

  let recommendationState = null, publishTarget = null, automaticState = null;
  let token = '', samples = [], sampleVersion = '', overview = null, timer = null, toastTimer = null;
  let selectedReport = '', selectedPath = '', selectedEvidence = null, reportSequence = 0;
  let loadedReportPayload = null, reportFilter = 'all', expandAllGroups = false;
  let sourceFilter = 'all', generation = 0, busy = false, polling = false;
  let confirmAction = null;
  let editorTarget = { mode: 'create', fileName: '', path: '', expectedSha256: '', overwriteSha256: '', pinnedPlatforms: [] };

  const platformName = p => p === 'qq' ? 'QQ 音乐' : '网易云';
  const stateName = s => ({ running: '检测中', completed: '已完成', canceled: '已取消', interrupted: '已中断', failed: '执行失败' }[s] || s);
  const date = s => s && !String(s).startsWith('0001-') ? new Date(s).toLocaleString('zh-CN', { hour12: false }) : '—';
  const duration = ms => ms == null ? '未核实' : `${Math.floor(ms / 60000)}:${String(Math.floor(ms / 1000) % 60).padStart(2, '0')}`;
  const formatBytes = n => !n ? '0 B' : n < 1024 ? `${n} B` : n < 1048576 ? `${(n / 1024).toFixed(1)} KiB` : `${(n / 1048576).toFixed(2)} MiB`;
  const outcomeName = s => ({ failed: '检测失败', unverified: '资源未验证', recognized_audio: '资源结构可识别', suspected_short_resource: '疑似短音频', suspected_promo_audio: '疑似推广或提示语音', unsupported: '不支持', canceled: '已取消' }[s] || s);
  const stageName = s => ({ probe: '检测执行', sample: '测试样例', initialization: '初始化', resolution: '地址解析', resource: '资源检查' }[s] || s);
  const originName = s => ({ probe: '检测环境或限制', sample: '测试样例', source: '脚本或上游接口', resource: '返回的资源' }[s] || s);
  const durationMethod = s => ({ mp4_mdhd: 'M4A 音轨元数据', mp3_xing: 'MP3 Xing 帧数', mp3_vbri: 'MP3 VBRI 帧数', mp3_complete_frames: '完整 MP3 逐帧时长', flac_streaminfo: 'FLAC STREAMINFO', ogg_eos_granule: '完整 Ogg 结束页采样位置' }[s] || s || '尚无可靠时长依据');
  const resourceReasonName = s => ({ suspected_encrypted_resource: '疑似加密资源', suspected_promo_audio: '疑似推广或提示语音', suspected_size_mismatch: '资源体积与预期不符', format_evidence_incomplete: '读取范围内证据不足', unsupported_or_unknown_format: '暂不支持或未知格式', ogg_evidence_incomplete: 'Ogg 音轨证据不足', ogg_codec_unsupported: 'Ogg 编码暂未支持', ogg_multiple_streams_unsupported: 'Ogg 多逻辑流暂未支持', ogg_invalid_structure: 'Ogg 结构异常', ogg_checksum_mismatch: 'Ogg 页校验失败', ogg_page_limit: 'Ogg 检查预算不足', ogg_identification_limit: 'Ogg 标识包超过预算' }[s] || s);
  const durationAssessment = r => r.assessment === 'suspected_short_resource' ? '疑似短音频' : r.assessment === 'no_short_duration_detected' ? '未发现明显偏短' : '未核实';

  function node(tag, text, cls) {
    const e = document.createElement(tag);
    if (text != null) e.textContent = text;
    if (cls) e.className = cls;
    return e;
  }

  function button(text, fn, cls = 'quiet') {
    const e = node('button', text, cls);
    e.type = 'button';
    e.addEventListener('click', fn);
    return e;
  }

  /* Theme Management (Light / Dark) */
  function currentTheme() {
    try {
      const saved = localStorage.getItem(themeKey);
      if (saved === 'dark' || saved === 'light') return saved;
    } catch {}
    if (typeof matchMedia === 'function' && matchMedia('(prefers-color-scheme: dark)').matches) {
      return 'dark';
    }
    return 'light';
  }

  function applyTheme(theme) {
    const root = document.documentElement;
    if (root && root.setAttribute) root.setAttribute('data-theme', theme);
    const btn = $('theme-toggle');
    if (btn) btn.textContent = theme === 'dark' ? '浅色' : '深色';
  }

  applyTheme(currentTheme());
  $('theme-toggle').addEventListener('click', () => {
    const next = currentTheme() === 'dark' ? 'light' : 'dark';
    try { localStorage.setItem(themeKey, next); } catch {}
    applyTheme(next);
  });

  function notice(text, isError = false) {
    clearTimeout(toastTimer);
    const el = $('notice');
    el.textContent = text;
    el.classList.toggle('is-error', isError);
    el.hidden = !text;
    if (text) {
      toastTimer = setTimeout(() => { el.hidden = true; }, isError ? 6500 : 4000);
    }
  }

  function askConfirm({ title = '确认操作', message = '', warning = '', okText = '确认', onConfirm }) {
    const dlg = $('confirm-dialog');
    $('confirm-title').textContent = title;
    $('confirm-message').textContent = message;
    $('confirm-warning').textContent = warning;
    $('confirm-warning').hidden = !warning;
    $('confirm-ok').textContent = okText;
    confirmAction = onConfirm;
    if (!dlg.open) dlg.showModal();
  }

  $('confirm-cancel').addEventListener('click', () => {
    confirmAction = null;
    $('confirm-dialog').close();
  });
  $('confirm-ok').addEventListener('click', async () => {
    const fn = confirmAction;
    confirmAction = null;
    $('confirm-dialog').close();
    if (fn) await fn();
  });

  function resultOutcome(result) {
    if (result.outcome) return result.outcome;
    if (result.resolution === 'canceled') return 'canceled';
    if (result.initialization === 'unsupported') return 'unsupported';
    if (result.resolution !== 'ok') return 'failed';
    if (result.resource?.status === 'recognized_audio') {
      return result.resource.assessment === 'suspected_short_resource'
        ? 'suspected_short_resource' : 'recognized_audio';
    }
    return result.resource?.status === 'unverified' ? 'unverified' : 'failed';
  }

  function reportSummary(results) {
    const summary = node('div', null, 'report-summary');
    for (const platform of ['qq', 'netease']) {
      const rows = results.filter(result => result.platform === platform);
      if (!rows.length) continue;
      const count = predicate => rows.filter(predicate).length;
      const recognized = count(result => result.resource?.status === 'recognized_audio');
      const short = count(result => resultOutcome(result) === 'suspected_short_resource');
      const failed = count(result => resultOutcome(result) === 'failed');
      const unknown = count(result => resultOutcome(result) === 'unverified');
      const encrypted = count(result => result.resource?.reasonCode === 'suspected_encrypted_resource');
      const duplicateFull = count(result => result.resource?.duplicateSampleIds?.length && result.resource.duplicateBy !== 'payload_sha256');
      const duplicatePartial = count(result => result.resource?.duplicateSampleIds?.length && result.resource.duplicateBy === 'payload_sha256');
      const unsupported = count(result => resultOutcome(result) === 'unsupported');
      const canceled = count(result => resultOutcome(result) === 'canceled');
      const dupParts = [];
      if (duplicateFull) dupParts.push(`${duplicateFull} 项与其他歌曲样例返回相同完整文件`);
      if (duplicatePartial) dupParts.push(`${duplicatePartial} 项与其他歌曲样例返回相同音频片段`);
      const text = `${platformName(platform)}：${recognized} 项结构可识别`
        + (short ? `（其中 ${short} 项疑似短音频）` : '')
        + `，${failed} 项失败，${unknown} 项资源未验证`
        + (encrypted ? `（其中 ${encrypted} 项疑似加密）` : '')
        + (unsupported ? `，${unsupported} 项不支持` : '')
        + (canceled ? `，${canceled} 项已取消` : '')
        + (dupParts.length ? `；${dupParts.join('，')}，需核对` : '');
      summary.append(node('p', text));
    }
    summary.append(node('p', '本报告检查资源结构和时长，未进行解码验证，也未确认歌曲内容身份。', 'muted small'));
    return summary;
  }

  function savedToken() {
    try { return sessionStorage.getItem(sessionKey) || ''; } catch { return ''; }
  }
  function saveToken() {
    try {
      if (token) sessionStorage.setItem(sessionKey, token);
      else sessionStorage.removeItem(sessionKey);
    } catch {}
  }

  function logout() {
    generation++;
    token = '';
    saveToken();
    overview = null;
    recommendationState = null;
    automaticState = null;
    clearTimeout(timer);
    $('workspace').hidden = true;
    $('main-tabs').hidden = true;
    $('identity').hidden = true;
    $('login-panel').hidden = false;
    $('password').value = '';
    if ($('custom-content')) $('custom-content').value = '';
    if ($('custom-name')) $('custom-name').value = '';
    for (const id of ['report-dialog', 'publish-dialog', 'manage-dialog', 'editor-dialog', 'confirm-dialog']) {
      if ($(id)?.open) $(id).close();
    }
  }

  async function openSession(username) {
    await loadSamples();
    saveToken();
    $('username').textContent = username;
    $('identity').hidden = false;
    $('main-tabs').hidden = false;
    $('login-panel').hidden = true;
    $('workspace').hidden = false;
    $('password').value = '';
    await refresh();
  }

  async function restoreSession() {
    token = savedToken();
    if (!token) return;
    const submit = $('login-form').querySelector('button');
    submit.disabled = true;
    const label = submit.textContent;
    submit.textContent = '正在恢复登录…';
    try {
      const data = await api('/auth/validate-token');
      await openSession(data.data.username);
    } catch (e) {
      token = '';
      $('login-error').textContent = e.status === 401 ? '登录已过期，请重新登录'
        : e.status === 403 ? '当前账号没有管理权限'
        : `恢复登录失败：${e.message}。可刷新重试或重新登录`;
    } finally {
      submit.disabled = false;
      submit.textContent = label;
    }
  }

  async function api(path, options = {}) {
    const current = generation;
    const headers = { 'Accept': 'application/json', ...options.headers };
    if (token) headers.Authorization = `Bearer ${token}`;
    if (options.body) headers['Content-Type'] = 'application/json';
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 25000);
    let response;
    try {
      response = await fetch(base + path, { ...options, headers, cache: 'no-store', credentials: 'omit', signal: controller.signal });
    } finally {
      clearTimeout(timeout);
    }
    let data;
    try {
      data = await response.json();
    } catch {
      throw Error('服务器返回了无法识别的响应');
    }
    if (current !== generation) throw Error('会话已改变');
    if (!response.ok) {
      if ((response.status === 401 || response.status === 403) && token) {
        logout();
        $('login-error').textContent = response.status === 401 ? '登录已过期，请重新登录' : '当前账号没有管理权限';
      }
      const error = Error(data.message || `请求失败（${response.status}）`);
      error.status = response.status;
      error.data = data;
      throw error;
    }
    return data;
  }

  async function action(work) {
    if (busy) return;
    busy = true;
    try {
      await work();
    } catch (e) {
      notice(e.message, true);
      if (e.status === 409) {
        try { await loadSamples(); } catch {}
      }
    } finally {
      busy = false;
      renderSources();
    }
  }

  async function loadSamples() {
    const data = await api('/admin/source-checks/samples');
    samples = data.samples || [];
    sampleVersion = data.version;
    renderSamples();
  }

  async function refresh() {
    if (!token || polling) return;
    polling = true;
    try {
      overview = await api('/admin/source-checks/overview');
      if (overview.sampleVersion !== sampleVersion) await loadSamples();
      await loadRecommendations();
      await loadAutomatic();
      renderCatalogBar();
      renderSources();
      renderTask();
      renderHistory();
      $('warning').textContent = overview.warning || '';
      $('warning').hidden = !overview.warning;
    } catch (e) {
      if (token) notice(e.message, true);
    } finally {
      polling = false;
      schedule();
    }
  }

  function activeAutoRunId() {
    const prog = automaticState?.progress;
    return prog && prog.state === 'running' ? prog.runId : '';
  }

  function schedule() {
    clearTimeout(timer);
    const active = overview?.activeRunId || activeAutoRunId();
    if (token && !document.hidden) {
      timer = setTimeout(refresh, active ? 2000 : 10000);
    }
  }

  function renderCatalogBar() {
    if (!overview) return;
    const cat = overview.catalog || {};
    const badge = $('catalog-badge');
    const summary = $('catalog-summary');
    if (!cat.available) {
      badge.textContent = '待初始化';
      badge.className = 'badge warn';
      summary.textContent = '尚未建立本地音源快照，请运行 sync-sources 或直接上传自定义音源';
      return;
    }
    const isCustomOnly = cat.tag === 'custom-only';
    badge.textContent = isCustomOnly ? '仅自定义快照' : (cat.tag || '已同步');
    badge.className = isCustomOnly ? 'badge custom' : 'badge good';
    const repoPart = isCustomOnly ? '尚未拉取 GitHub Release' : `${cat.repo || 'GitHub'} · Release ${cat.tag || '—'}`;
    summary.textContent = `${repoPart} · 同步脚本 ${cat.syncedCount || 0} 个 · 自定义 ${cat.customCount || 0} 个 · 更新于 ${date(cat.publishedAt)}`;
  }

  /* CSP-safe SVG micro health bar (uses XML attributes, zero inline CSS styles) */
  function createHealthBarSvg(health) {
    if (typeof document.createElementNS !== 'function') return null;
    const good = Math.max(0, (health.Recognized || 0) - (health.Short || 0));
    const warn = (health.Short || 0) + (health.Unverified || 0);
    const bad = health.Failed || 0;
    const neutral = (health.Unsupported || 0) + (health.Canceled || 0);
    const total = good + warn + bad + neutral;
    if (total <= 0) return null;
    const ns = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('viewBox', '0 0 100 5');
    svg.setAttribute('width', '100%');
    svg.setAttribute('height', '5');
    svg.setAttribute('class', 'health-bar');
    svg.setAttribute('aria-hidden', 'true');
    let offset = 0;
    for (const [count, cls] of [[good, 'seg-good'], [warn, 'seg-warn'], [bad, 'seg-bad'], [neutral, 'seg-neutral']]) {
      if (!count) continue;
      const w = (count / total) * 100;
      const rect = document.createElementNS(ns, 'rect');
      rect.setAttribute('x', offset.toFixed(2));
      rect.setAttribute('y', '0');
      rect.setAttribute('width', Math.max(w, 1).toFixed(2));
      rect.setAttribute('height', '5');
      rect.setAttribute('class', cls);
      svg.append(rect);
      offset += w;
    }
    return svg;
  }

  function healthCell(health, path, platform, hash) {
    const td = node('td');
    if (!health) {
      td.append(node('span', '暂无匹配记录', 'badge'));
      return td;
    }
    const wrap = node('div', null, 'health-wrap');
    const bar = createHealthBarSvg(health);
    if (bar) wrap.append(bar);

    const badges = node('div', null, 'health');
    for (const [key, label, cls] of [
      ['Recognized', '结构可识别', 'good'],
      ['Short', '疑似短音频', 'warn'],
      ['Failed', '失败', 'bad'],
      ['Unverified', '资源未验证', ''],
      ['Unsupported', '不支持', ''],
      ['Canceled', '已取消', ''],
    ]) {
      if (health[key]) badges.append(node('span', `${health[key]} ${label}`, `badge ${cls}`.trim()));
    }
    if (health.SuspectedEncrypted) badges.append(node('span', `未验证中 ${health.SuspectedEncrypted} 项疑似加密`, 'badge warn'));
    if (health.Duplicate) badges.append(node('span', `其中 ${health.Duplicate} 项重复资源，需核对`, 'badge warn'));
    if (health.Limited) badges.append(node('span', `失败中 ${health.Limited} 项涉及检测限制`, 'badge warn'));
    wrap.append(badges);

    const foot = node('div', null, 'health-foot');
    if (health.avgElapsedMs > 0) foot.append(node('span', `均值 ${health.avgElapsedMs} ms`, 'subtext mono'));
    if (health.Stale) foot.append(node('span', '结果已过期', 'subtext'));
    if (foot.children.length) wrap.append(foot);

    wrap.append(button(`${platformName(platform)}详情 · ${date(health.CheckedAt)}`, () => showReport(health.RunID, path, { platform, hash, refs: health.Evidence }), 'quiet small'));
    td.append(wrap);
    return td;
  }

  function rowTraits(row) {
    const policies = automaticState?.policies || {};
    let isRecommended = false, isPreferred = false, isBlocked = false;
    if (automaticState?.enabled) {
      for (const p of ['qq', 'netease']) {
        const plat = automaticState.platforms?.[p] || {};
        const curPath = plat.targetPath || plat.evidence?.target?.path || '';
        if (plat.targetSha256 === row.sha256 && (!curPath || curPath === row.path)) isRecommended = true;
        if ((policies.preferred || []).some(pr => pr.platform === p && pr.path === row.path)) isPreferred = true;
        if ((policies.blocked || []).some(b => b.platform === p && ((b.scope === 'path' && b.value === row.path) || (b.scope === 'sha256' && b.value === row.sha256)))) isBlocked = true;
      }
    }
    if (recommendationState?.current?.scriptSha256 === row.sha256) isRecommended = true;
    const qq = row.platforms?.qq, ne = row.platforms?.netease;
    const tested = Boolean(qq || ne);
    const recognized = Math.max(0, (qq?.Recognized || 0) - (qq?.Short || 0)) + Math.max(0, (ne?.Recognized || 0) - (ne?.Short || 0));
    const failed = (qq?.Failed || 0) + (ne?.Failed || 0) + (qq?.Short || 0) + (ne?.Short || 0);
    const latencies = [qq?.avgElapsedMs, ne?.avgElapsedMs].filter(v => v > 0);
    const bestLatency = latencies.length ? Math.min(...latencies) : Number.MAX_SAFE_INTEGER;
    return {
      isCustom: Boolean(row.custom || String(row.path || '').startsWith('自定义/')),
      isRecommended,
      isPreferred,
      isBlocked,
      tested,
      healthy: recognized > 0,
      hasFailure: failed > 0,
      recognized,
      failed,
      bestLatency,
    };
  }

  function matchesSourceFilter(row, traits) {
    switch (sourceFilter) {
      case 'custom': return traits.isCustom;
      case 'featured': return traits.isRecommended || traits.isPreferred;
      case 'healthy': return traits.healthy && !traits.isBlocked;
      case 'attention': return traits.isBlocked || (traits.tested && (!traits.healthy || traits.hasFailure));
      case 'untested': return !traits.tested;
      default: return true;
    }
  }

  function sortRows(list) {
    const mode = $('sort-order')?.value || 'default';
    return [...list].sort((a, b) => {
      const ta = a.traits, tb = b.traits;
      if (mode === 'health') {
        if (ta.recognized !== tb.recognized) return tb.recognized - ta.recognized;
        if (ta.failed !== tb.failed) return ta.failed - tb.failed;
        if (ta.bestLatency !== tb.bestLatency) return ta.bestLatency - tb.bestLatency;
      } else if (mode === 'latency') {
        if (ta.bestLatency !== tb.bestLatency) return ta.bestLatency - tb.bestLatency;
        if (ta.recognized !== tb.recognized) return tb.recognized - ta.recognized;
      } else if (mode === 'name') {
        return a.row.name.localeCompare(b.row.name, 'zh-CN');
      } else {
        const score = t => (t.isRecommended ? 100 : 0) + (t.isCustom ? 50 : 0) + (t.isPreferred ? 25 : 0) - (t.isBlocked ? 40 : 0);
        const sa = score(ta), sb = score(tb);
        if (sa !== sb) return sb - sa;
      }
      return a.index - b.index;
    });
  }

  function renderSources() {
    if (!overview) return;
    const allSources = overview.sources || [];
    const q = $('search').value.trim().toLowerCase();
    const enriched = allSources.map((row, index) => ({ row, index, traits: rowTraits(row) }));
    const filtered = sortRows(enriched.filter(({ row, traits }) => {
      const textMatch = !q || `${row.name} ${row.path} ${row.sha256}`.toLowerCase().includes(q);
      return textMatch && matchesSourceFilter(row, traits);
    }));

    $('source-rows').replaceChildren();
    $('source-count').textContent = allSources.length;
    $('tested-count').textContent = allSources.filter(x => Object.keys(x.platforms || {}).length > 0).length;
    $('sample-count').textContent = samples.filter(x => x.enabled).length;
    const customTotal = enriched.filter(x => x.traits.isCustom).length;
    for (const child of $('filter-pills')?.children || []) {
      if (child.dataset?.filter === 'custom') {
        child.textContent = customTotal > 0 ? `自定义 (${customTotal})` : '自定义';
      }
    }
    const anyTaskRunning = Boolean(overview.activeRunId || activeAutoRunId());
    $('check-all').disabled = busy || anyTaskRunning || !allSources.length || !samples.some(x => x.enabled);
    $('source-empty').textContent = allSources.length === 0
      ? '当前尚无音源脚本，请先运行音源同步或点击上方“+ 新建 / 上传自定义”。'
      : '没有匹配当前搜索或筛选条件的音源。';
    $('source-empty').hidden = filtered.length > 0;

    for (const { row, traits } of filtered) {
      const tr = node('tr');
      const nameCell = node('td');
      const titleLine = node('div', null, 'source-title-line');
      titleLine.append(node('span', row.name, 'source-name'));
      if (traits.isCustom) {
        titleLine.append(node('span', '自定义', 'badge custom'));
      } else if (row.directory === '优质') {
        titleLine.append(node('span', '优质', 'badge good'));
      }
      nameCell.append(titleLine, node('div', `${row.path} · ${row.sha256.slice(0, 8)}`, 'subtext mono'));

      const tags = node('div', null, 'source-tags');
      if (automaticState?.enabled) {
        const policies = automaticState.policies || {};
        for (const p of ['qq', 'netease']) {
          const tag = p === 'qq' ? 'QQ' : '网易';
          const plat = automaticState.platforms?.[p] || {};
          const curPath = plat.targetPath || plat.evidence?.target?.path || '';
          if (plat.targetSha256 === row.sha256 && (!curPath || curPath === row.path)) {
            const pinned = (plat.mode || 'auto') === 'pinned';
            tags.append(node('span', pinned ? `${tag}指定` : `${tag}推荐`, pinned ? 'badge warn' : 'badge good'));
          }
          if ((policies.preferred || []).some(pr => pr.platform === p && pr.path === row.path)) {
            tags.append(node('span', `${tag}置顶`, 'badge'));
          }
          if ((policies.blocked || []).some(b => b.platform === p && ((b.scope === 'path' && b.value === row.path) || (b.scope === 'sha256' && b.value === row.sha256)))) {
            tags.append(node('span', `${tag}已屏蔽`, 'badge bad'));
          }
        }
      }
      if (recommendationState?.current?.scriptSha256 === row.sha256) {
        tags.append(node('span', '旧版全局推荐', 'badge'));
      }
      if (tags.children.length) nameCell.append(tags);

      tr.append(
        nameCell,
        healthCell(row.platforms?.qq, row.path, 'qq', row.sha256),
        healthCell(row.platforms?.netease, row.path, 'netease', row.sha256),
      );

      const ops = node('td');
      const group = node('div', null, 'actions');
      const checkBtn = button('检测', () => start(row.path), 'secondary sm');
      checkBtn.disabled = busy || anyTaskRunning || !samples.some(x => x.enabled);
      group.append(checkBtn);

      group.append(button(traits.isCustom ? '编辑' : '代码', () => inspectScript(row), 'secondary sm'));

      if (automaticState?.enabled) {
        group.append(button('策略', () => openManage(row), 'quiet sm'));
      } else {
        group.append(button(recommendationState?.current?.scriptSha256 === row.sha256 ? '已推荐' : '设为推荐', () => openPublish(row), 'quiet sm'));
      }
      if (traits.isCustom) {
        group.append(button('删除', () => promptDeleteCustom(row), 'quiet sm danger'));
      }
      ops.append(group);
      tr.append(ops);
      $('source-rows').append(tr);
    }
  }

  function renderTask() {
    const manualId = overview?.activeRunId;
    const autoId = activeAutoRunId();
    const activeId = manualId || autoId || '';
    $('task-panel').hidden = !activeId;
    if (!activeId) return;
    const run = overview?.runs?.find(x => x.runId === activeId) || automaticState?.progress;
    $('task-title').textContent = autoId === activeId ? '自动巡检运行中' : '手动音源检测中';
    $('task-count').textContent = run ? `${run.completed} / ${run.planned}` : '正在准备…';
    $('task-progress').max = run?.planned || 1;
    $('task-progress').value = run?.completed || 0;
    $('cancel-task').disabled = false;
  }

  function renderHistory() {
    const runs = overview?.runs || [];
    if ($('run-tab-count')) $('run-tab-count').textContent = runs.length;
    $('history-list').replaceChildren();
    if (!runs.length) {
      $('history-list').append(node('p', '暂无检测记录。可在音源列表点击“检测”运行首次诊断。', 'empty'));
      return;
    }
    for (const run of runs) {
      const row = node('div', null, 'history-row');
      const meta = node('div');
      const badgeCls = run.state === 'completed' ? 'good' : run.state === 'failed' ? 'bad' : run.state === 'running' ? 'warn' : '';
      meta.append(
        node('span', stateName(run.state), `badge ${badgeCls}`.trim()),
        node('span', `完成 ${run.completed}/${run.planned} 项`, 'mono small'),
        node('span', date(run.startedAt), 'muted small'),
        node('span', run.runId, 'muted small mono'),
      );
      row.append(meta, button('查看报告', () => showReport(run.runId), 'secondary sm'));
      $('history-list').append(row);
    }
  }

  async function loadRecommendations() {
    const data = await api('/admin/source-recommendations');
    recommendationState = data;
    const current = data.current || {};
    $('recommendation-current').textContent = current.releaseId
      ? `${current.originalName} · ${current.scriptSha256.slice(0, 12)} · ${date(current.publishedAt)}`
      : '暂未发布推荐音源';
    $('recommendation-note').textContent = '旧版客户端单脚本推荐。'
      + (data.enabled ? '' : '公共推荐入口尚未启用，请在服务配置启用 source_recommendation.enabled。 ')
      + (current.note || '');
    $('recommendation-history').replaceChildren();
    for (const item of data.history || []) {
      const row = node('div', null, 'history-row');
      row.append(node('span', `${item.originalName} · ${item.scriptSha256.slice(0, 12)} · ${date(item.publishedAt)}`, 'small'));
      if (item.releaseId !== current.releaseId) {
        row.append(button('回退到此版本', () => openPublish(item, true), 'secondary sm'));
      }
      $('recommendation-history').append(row);
    }
  }

  const automaticReasons = {
    initial_source_selected: '已检测合格并发布',
    current_source_healthy: '当前推荐符合检查条件，继续使用',
    awaiting_failure_recheck: '当前推荐检查异常，等待一次复测',
    searching_replacement: '复测仍异常，正在寻找替代音源',
    replaced_after_failed_recheck: '已找到合格替代音源并发布',
    searching_initial_source: '正在寻找首个合格音源',
    comparing_candidates: '已发现可用候选，正在小窗口择优',
    no_eligible_source: '本轮未找到合格音源，等待下次搜索',
    probe_limited: '检测受到环境限制，保留当前推荐',
    insufficient_samples: '测试样例不足',
    publication_inputs_changed: '发布前输入已变化，重新检查',
    awaiting_check: '等待检查',
    rollback_and_pause: '回退并暂停',
    pinned_source_unhealthy: '人工指定源异常，等待人工处理',
    blocked_by_policy: '当前源已被屏蔽，等待替换',
    sustained_evidence_improvement: '历史版本：多轮证据改善',
  };
  const platformModeLabel = m => ({ auto: '自动维护', pinned: '人工指定', paused: '已暂停' }[m] || '自动维护');

  async function loadAutomatic() {
    automaticReasons.check_failed_retry_scheduled = '本轮检查失败，已安排重试';
    automaticReasons.check_canceled = '本轮已取消，等待下次巡检';
    const data = await api('/admin/source-recommendations/automatic');
    automaticState = data;
    if ($('recommendation-panel') && data.enabled && !$('recommendation-panel').dataset?.userToggled) {
      $('recommendation-panel').open = false;
    }
    $('automatic-mode').textContent = !data.enabled
      ? '尚未启用：在服务配置启用 source_recommendation.automatic.enabled。'
      : data.paused
        ? '自动维护已暂停，已发布推荐仍可使用。'
        : `自动维护中 · 最近完成 ${date(data.runtime?.lastCompleted)} · 候选搜索剩余 ${data.runtime?.queue?.length || 0} 项${data.runtime?.lastError ? ' · 检查待重试' : ''}`;
    if (data.enabled) {
      const r = data.runtime || {};
      $('automatic-mode').textContent += ` · 已完成 ${r.completedTasks || 0} 项，资源读取 ${((r.resourceBytes || 0) / 1048576).toFixed(1)} MiB（不含脚本接口流量）`;
      if (data.progress) $('automatic-mode').textContent += ` · 当前批次 ${data.progress.completed}/${data.progress.planned}`;
    }
    $('automatic-platforms').replaceChildren();
    for (const platform of ['qq', 'netease']) {
      const h = data.platforms[platform], e = h.evidence, hasTarget = !!h.targetSha256;
      const card = node('div', null, 'platform-card'), mode = h.mode || 'auto';
      const head = node('div', null, 'platform-card-head');
      const modeCls = mode === 'auto' ? 'good' : mode === 'pinned' ? 'warn' : '';
      head.append(node('h3', platformName(platform)), node('span', platformModeLabel(mode), `badge ${modeCls}`.trim()));

      const targetLabel = e?.target?.name || h.targetPath || (hasTarget ? '已发布，等待本轮检查' : '暂未发布推荐');
      card.append(
        head,
        node('p', targetLabel, 'platform-card-title'),
        node('p', e ? `${e.p}/${e.n} 项符合资源检查条件 · ${e.v} 项有时长依据` : '尚无本轮检查证据', 'muted small'),
      );
      if (hasTarget) {
        const healthLabel = ({ available: '有符合条件的资源', degraded: '检查异常', limited: '检查受限', unavailable: '待检查' })[h.health] || '待检查';
        card.append(node('p', `${healthLabel}${e && h.stale ? ' · 证据已过期' : ''}`, 'small'));
      }
      card.append(node('p', automaticReasons[h.decisionReason] || h.decisionReason || '等待检查', 'small'));
      card.append(node('p', hasTarget ? `${h.failedChecks === 1 ? '异常复测' : '下次巡检'} ${date(h.nextCheck)}` : `下次候选搜索 ${date(data.runtime?.fullDue)}`, 'muted small'));

      if (data.enabled) {
        const acts = node('div', null, 'platform-card-actions');
        const nextMode = mode === 'paused' ? 'auto' : 'paused';
        acts.append(button(mode === 'paused' ? '恢复' : '暂停', () => action(() => automaticAction('control', { platform, mode: nextMode })), 'secondary sm'));
        if (mode === 'pinned') acts.append(button('切回自动', () => action(() => automaticAction('control', { platform, mode: 'auto' })), 'secondary sm'));
        acts.append(button('巡检', () => action(() => automaticAction('check', { platform })), 'quiet sm'));
        if (data.state?.previousPlanId) acts.append(button('回退', () => action(() => automaticAction('rollback', { platform, fromPlanId: data.state.previousPlanId })), 'quiet sm'));
        card.append(acts);
      }
      $('automatic-platforms').append(card);
    }
    $('automatic-control').textContent = data.paused ? '恢复自动维护' : '暂停自动维护';
    $('automatic-control').disabled = !data.enabled;
    $('automatic-check').disabled = !data.enabled || data.paused || !!overview?.activeRunId;
    $('automatic-rollback').disabled = !data.state?.previousPlanId;
  }

  async function automaticAction(act, extra = {}) {
    if (!automaticState) return;
    const state = automaticState.state;
    await api('/admin/source-recommendations/automatic/' + act, {
      method: 'POST',
      body: JSON.stringify({ expectedPlanId: state.currentPlanId, expectedControlRevision: state.controlRevision, ...extra }),
    });
    await refresh();
  }

  $('automatic-control').addEventListener('click', () => action(() => automaticAction('control', { paused: !automaticState.paused })));
  $('automatic-check').addEventListener('click', () => action(() => automaticAction('check')));
  $('automatic-rollback').addEventListener('click', () => action(() => automaticAction('rollback', { fromPlanId: automaticState.state.previousPlanId })));
  $('automatic-history').addEventListener('click', () => action(async () => {
    const panel = $('automatic-history-panel') || $('automatic-history-list');
    if (panel && !panel.hidden && $('automatic-history-list').children.length > 0) {
      panel.hidden = true;
      return;
    }
    const data = await api('/admin/source-recommendations/automatic/history');
    $('automatic-history-list').replaceChildren();
    if (!data.history?.length) {
      $('automatic-history-list').append(node('p', '暂无自动决策记录。', 'muted small'));
    }
    for (const d of data.history || []) {
      const row = node('div', null, 'history-row');
      const info = node('div');
      info.append(node('span', `${date(d.at)} · ${d.actor} · ${automaticReasons[d.reason] || d.reason} · ${d.planId}`, 'small'));
      if (d.evidence) {
        info.append(node('span', `${d.evidence.target.name} (${d.evidence.p}/${d.evidence.n} 通过 · ${d.evidence.probeVersion})`, 'muted small'));
      }
      if (d.confirmation) {
        const gains = Object.keys(d.confirmation.gains || {});
        info.append(node('span', `历史确认 ${d.confirmation.rounds.length} 轮 · 新增证据 ${gains.length} 首`, 'muted small'));
      }
      row.append(info, button('回退并暂停', () => action(() => automaticAction('rollback', { fromPlanId: d.planId })), 'secondary sm'));
      $('automatic-history-list').append(row);
    }
    if ($('automatic-history-panel')) $('automatic-history-panel').hidden = false;
    $('automatic-history-list').hidden = false;
  }));
  $('close-automatic-history')?.addEventListener('click', () => {
    if ($('automatic-history-panel')) $('automatic-history-panel').hidden = true;
  });

  /* Custom Source Upload / Viewer / Online Editor */
  function extractClientMeta(text) {
    const head = String(text || '').slice(0, 16384);
    const found = {};
    for (const raw of head.split('\n')) {
      const at = raw.indexOf('@');
      if (at < 0) continue;
      const m = raw.slice(at + 1).match(/^(name|version|author|description)\s*[:：\s]\s*(.+)$/);
      if (m && !found[m[1]]) found[m[1]] = m[2].replace(/\*\/\s*$/, '').trim();
    }
    const parts = [];
    if (found.name) parts.push(`名称：${found.name}`);
    if (found.version) parts.push(`版本：${found.version}`);
    if (found.author) parts.push(`作者：${found.author}`);
    if (found.description) parts.push(`简介：${found.description}`);
    return parts.length ? parts.join(' · ') : '未标注脚本头注释（@name / @version / @author）';
  }

  function updateParsedMetaPreview() {
    const content = $('custom-content').value;
    const bytes = new TextEncoder().encode(content).length;
    $('script-parsed-meta').textContent = content.trim()
      ? `${extractClientMeta(content)} · ${formatBytes(bytes)}`
      : '尚未输入脚本内容';
  }

  function findPinnedPlatforms(path, sha256) {
    if (!automaticState?.enabled || automaticState.paused) return [];
    const list = [];
    for (const p of ['qq', 'netease']) {
      const plat = automaticState.platforms?.[p] || {};
      const curPath = plat.targetPath || plat.evidence?.target?.path || '';
      if ((plat.mode || 'auto') === 'pinned' && plat.targetSha256 === sha256 && (!curPath || curPath === path)) {
        list.push(p);
      }
    }
    return list;
  }

  function resetEditorAlerts() {
    editorTarget.overwriteSha256 = '';
    $('editor-conflict').hidden = true;
    $('editor-conflict').textContent = '';
    $('editor-error').textContent = '';
    $('save-custom').textContent = editorTarget.mode === 'edit' ? '保存修改' : '保存并发布';
  }

  function openCreateCustom(prefillName = '', prefillContent = '') {
    editorTarget = { mode: 'create', fileName: '', path: '', expectedSha256: '', overwriteSha256: '', pinnedPlatforms: [] };
    $('editor-eyebrow').textContent = 'CUSTOM SOURCE';
    $('editor-title').textContent = prefillContent ? '另存为自定义音源' : '新建 / 上传自定义音源';
    $('drop-zone').hidden = false;
    $('custom-file').value = '';
    $('custom-name').readOnly = false;
    $('custom-name').value = prefillName;
    $('custom-content').readOnly = false;
    $('custom-content').value = prefillContent;
    $('sync-pinned-wrap').hidden = true;
    $('download-script').hidden = true;
    $('fork-script').hidden = true;
    $('delete-custom-btn').hidden = true;
    $('save-custom').hidden = false;
    resetEditorAlerts();
    updateParsedMetaPreview();
    if (!$('editor-dialog').open) $('editor-dialog').showModal();
  }

  async function inspectScript(row) {
    await action(async () => {
      const data = await api('/admin/source-content?path=' + encodeURIComponent(row.path));
      const editable = Boolean(data.editable);
      const pinned = editable ? findPinnedPlatforms(data.path, data.sha256) : [];
      editorTarget = {
        mode: editable ? 'edit' : 'view',
        fileName: data.fileName,
        path: data.path,
        expectedSha256: data.sha256,
        overwriteSha256: '',
        pinnedPlatforms: pinned,
      };
      $('editor-eyebrow').textContent = editable ? 'EDIT CUSTOM SOURCE' : 'SCRIPT INSPECTOR';
      $('editor-title').textContent = editable ? `编辑自定义音源 · ${data.fileName}` : `查看音源脚本 · ${data.fileName}`;
      $('drop-zone').hidden = !editable;
      $('custom-file').value = '';
      $('custom-name').value = editable ? data.fileName : data.path;
      $('custom-name').readOnly = true;
      $('custom-content').value = data.content || '';
      $('custom-content').readOnly = !editable;

      if (pinned.length > 0) {
        $('sync-pinned').checked = true;
        $('sync-pinned-label').textContent = `保存后同步更新已人工指定该脚本的平台推荐（${pinned.map(platformName).join('、')}）`;
        $('sync-pinned-wrap').hidden = false;
      } else {
        $('sync-pinned-wrap').hidden = true;
      }

      $('download-script').hidden = false;
      $('fork-script').hidden = false;
      $('fork-script').textContent = editable ? '另存为新副本' : '另存为自定义副本';
      $('delete-custom-btn').hidden = !editable;
      $('save-custom').hidden = !editable;
      resetEditorAlerts();
      updateParsedMetaPreview();
      if (!$('editor-dialog').open) $('editor-dialog').showModal();
    });
  }

  async function loadLocalScriptFile(file) {
    if (!file) return;
    if (file.size > 2 * 1024 * 1024) {
      $('editor-error').textContent = `文件过大（${formatBytes(file.size)}），自定义音源单文件上限为 2 MiB`;
      return;
    }
    const text = await file.text();
    if (editorTarget.mode === 'create' && !$('custom-name').value.trim()) {
      $('custom-name').value = file.name;
    }
    $('custom-content').value = text;
    resetEditorAlerts();
    updateParsedMetaPreview();
  }

  $('open-upload').addEventListener('click', () => openCreateCustom());
  $('close-editor').addEventListener('click', () => $('editor-dialog').close());
  $('cancel-editor').addEventListener('click', () => $('editor-dialog').close());
  $('custom-content').addEventListener('input', () => {
    if (editorTarget.overwriteSha256) resetEditorAlerts();
    updateParsedMetaPreview();
  });
  $('custom-name').addEventListener('input', () => {
    if (editorTarget.overwriteSha256) resetEditorAlerts();
  });
  $('custom-file').addEventListener('change', e => loadLocalScriptFile(e.target.files?.[0]));

  const dz = $('drop-zone');
  dz.addEventListener('dragover', e => { e.preventDefault(); dz.classList.toggle('is-dragover', true); });
  dz.addEventListener('dragleave', () => dz.classList.toggle('is-dragover', false));
  dz.addEventListener('drop', e => {
    e.preventDefault();
    dz.classList.toggle('is-dragover', false);
    if (editorTarget.mode !== 'view') loadLocalScriptFile(e.dataTransfer?.files?.[0]);
  });

  $('download-script').addEventListener('click', () => {
    const content = $('custom-content').value;
    const fileName = editorTarget.fileName || 'source.js';
    const blob = new Blob([content], { type: 'application/javascript;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const a = node('a');
    a.href = url;
    a.download = fileName;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  });

  $('fork-script').addEventListener('click', () => {
    const rawName = editorTarget.fileName || 'custom.js';
    const nextName = editorTarget.mode === 'edit'
      ? `${rawName.replace(/\.js$/i, '')}-copy.js`
      : rawName;
    openCreateCustom(nextName, $('custom-content').value);
  });

  $('delete-custom-btn').addEventListener('click', () => {
    if (editorTarget.mode !== 'edit') return;
    const row = (overview?.sources || []).find(s => s.path === editorTarget.path) || {
      name: editorTarget.fileName.replace(/\.js$/i, ''),
      path: editorTarget.path,
      sha256: editorTarget.expectedSha256,
      custom: true,
    };
    $('editor-dialog').close();
    promptDeleteCustom(row);
  });

  $('editor-form').addEventListener('submit', async event => {
    event.preventDefault();
    if (busy || editorTarget.mode === 'view') return;
    let name = $('custom-name').value.trim();
    if (!name) return;
    if (!/\.js$/i.test(name)) name += '.js';
    const content = $('custom-content').value;
    const bytes = new TextEncoder().encode(content).length;
    if (bytes === 0 || bytes > 2 * 1024 * 1024) {
      $('editor-error').textContent = bytes === 0 ? '脚本内容不能为空' : '脚本内容超过 2 MiB 上限';
      return;
    }

    busy = true;
    $('save-custom').disabled = true;
    $('editor-error').textContent = '';
    try {
      const expectedSha256 = editorTarget.overwriteSha256 || editorTarget.expectedSha256 || '';
      const pinnedToSync = [...editorTarget.pinnedPlatforms];
      if (editorTarget.mode === 'create' && editorTarget.overwriteSha256) {
        for (const p of findPinnedPlatforms(`自定义/${name}`, editorTarget.overwriteSha256)) {
          if (!pinnedToSync.includes(p)) pinnedToSync.push(p);
        }
      }
      const shouldSyncPinned = pinnedToSync.length > 0
        && (editorTarget.mode !== 'edit' || $('sync-pinned').checked)
        && automaticState?.enabled;

      const res = await api('/admin/custom-sources', {
        method: 'POST',
        body: JSON.stringify({ name, content, expectedSha256 }),
      });

      // Custom file commit succeeded; isolate optional recommendation sync so
      // a secondary error never leaves the editor open with a stale expectedSha256.
      let syncedPlatforms = [];
      let syncWarning = '';
      if (!res.reused && shouldSyncPinned) {
        try {
          for (const p of pinnedToSync) {
            await automaticAction('select', { platform: p, path: res.script.path, sha256: res.script.sha256, mode: 'pinned' });
            syncedPlatforms.push(platformName(p));
          }
        } catch (syncErr) {
          syncWarning = syncErr.message;
        }
      }

      $('editor-dialog').close();
      await refresh();
      if (syncWarning) {
        notice(`自定义音源已保存，但同步平台人工指定推荐未完成（${syncWarning}），请在策略管理中确认`, true);
      } else {
        notice(res.reused
          ? '脚本内容未变化'
          : syncedPlatforms.length
            ? `自定义音源已保存，并同步更新了 ${syncedPlatforms.join('、')} 的人工指定推荐`
            : `自定义音源“${res.script.name}”已保存并发布到音源快照`);
      }
    } catch (e) {
      if (e.status === 409 && e.data?.currentSha256) {
        editorTarget.overwriteSha256 = e.data.currentSha256;
        $('editor-conflict').textContent = editorTarget.mode === 'create'
          ? `已存在同名自定义脚本“${name}”。如确认覆盖原文件，请再次点击“确认覆盖保存”。`
          : `检测到磁盘上的“${name}”版本已变化（可能由其他会话修改或命令行回滚引起）。如确认以当前内容覆盖，请再次点击“确认覆盖保存”。`;
        $('editor-conflict').hidden = false;
        $('save-custom').textContent = '确认覆盖保存';
      } else {
        $('editor-error').textContent = e.message;
        if (e.status === 409) await refresh();
      }
    } finally {
      busy = false;
      $('save-custom').disabled = false;
      renderSources();
    }
  });

  function promptDeleteCustom(row) {
    const fileName = String(row.path || '').replace(/^自定义\//, '');
    const activeIn = [];
    if (automaticState?.enabled) {
      for (const p of ['qq', 'netease']) {
        const plat = automaticState.platforms?.[p] || {};
        const curPath = plat.targetPath || plat.evidence?.target?.path || '';
        if (plat.targetSha256 === row.sha256 && (!curPath || curPath === row.path)) {
          activeIn.push(platformName(p));
        }
      }
    }
    if (recommendationState?.current?.scriptSha256 === row.sha256) {
      activeIn.push('旧版单脚本推荐');
    }
    const warnText = activeIn.length
      ? `注意：该脚本当前正作为 ${activeIn.join('、')} 的推荐音源（已归档的推荐文件不会立即中断客户端，但删除后后续无法继续巡检该路径）。`
      : '';
    askConfirm({
      title: '删除自定义音源',
      message: `确定从服务器永久删除“${row.path}”吗？删除后将立即生成新快照。`,
      warning: warnText,
      okText: '确认删除',
      onConfirm: () => action(async () => {
        await api('/admin/custom-sources/' + encodeURIComponent(fileName), {
          method: 'DELETE',
          body: JSON.stringify({ expectedSha256: row.sha256 }),
        });
        notice(`已删除自定义音源“${fileName}”`);
        await refresh();
      }),
    });
  }

  /* Policy Management & Legacy Publish Dialogs */
  function openManage(row) {
    const dlg = $('manage-dialog');
    if (!dlg || !automaticState) return;
    const isCustom = Boolean(row.custom || String(row.path || '').startsWith('自定义/'));
    $('manage-target').textContent = `${row.name} · ${row.path} · ${row.sha256.slice(0, 12)}`;
    const box = $('manage-platforms');
    box.replaceChildren();
    const policies = automaticState.policies || {};
    const runAndRefresh = async fn => {
      await action(fn);
      const updated = (overview?.sources || []).find(x => x.path === row.path);
      if (updated && dlg.open) openManage(updated);
    };
    for (const p of ['qq', 'netease']) {
      const sec = node('section', null, 'manage-box');
      const plat = automaticState.platforms?.[p] || {};
      const curPath = plat.targetPath || plat.evidence?.target?.path || '';
      const isCur = plat.targetSha256 === row.sha256 && (!curPath || curPath === row.path);
      const isPinned = isCur && (plat.mode || 'auto') === 'pinned';
      const matchedBlocks = (policies.blocked || []).filter(b => b.platform === p && ((b.scope === 'path' && b.value === row.path) || (b.scope === 'sha256' && b.value === row.sha256)));
      const isBlocked = matchedBlocks.length > 0;
      const isPref = (policies.preferred || []).some(pr => pr.platform === p && pr.path === row.path);
      sec.append(node('h3', platformName(p)));
      const stText = isBlocked ? '状态：已屏蔽' : isPinned ? '状态：已人工指定' : isCur ? '状态：当前自动推荐' : isPref ? '状态：优先候选' : '状态：正常参与候选';
      sec.append(node('p', stText, 'muted small'));
      const acts = node('div', null, 'manage-box-actions');
      const selectLabel = isPinned ? '当前已是人工指定' : isCur ? '锁定当前推荐（人工指定）' : '设为该平台推荐（人工指定）';
      const selectBtn = button(selectLabel, () => runAndRefresh(() => automaticAction('select', { platform: p, path: row.path, sha256: row.sha256, mode: 'pinned' })), isPinned ? 'secondary sm' : 'primary sm');
      selectBtn.disabled = busy || isPinned;
      const prefBtn = button(isPref ? '取消置顶' : '置顶为优先候选', () => runAndRefresh(() => automaticAction('policy', { action: isPref ? 'unprefer' : 'prefer', platform: p, value: row.path })), 'secondary sm');
      const blockBtn = button(isBlocked ? '解除屏蔽' : '屏蔽此音源', () => runAndRefresh(async () => {
        if (!isBlocked) {
          await automaticAction('policy', { action: 'block', platform: p, scope: 'path', value: row.path });
          return;
        }
        for (const b of matchedBlocks) {
          await automaticAction('policy', { action: 'unblock', platform: p, scope: b.scope, value: b.value });
        }
      }), isBlocked ? 'secondary sm' : 'secondary sm danger');
      acts.append(selectBtn, prefBtn, blockBtn);
      sec.append(acts);
      box.append(sec);
    }
    const leg = $('manage-legacy');
    leg.replaceChildren();
    const legLeft = node('div', null, 'actions');
    legLeft.append(
      node('span', '旧版单脚本推荐：', 'muted small'),
      button(recommendationState?.current?.scriptSha256 === row.sha256 ? '已全局推荐' : '设为全局推荐', () => { dlg.close(); openPublish(row); }, 'quiet sm'),
    );
    leg.append(legLeft);
    if (isCustom) {
      leg.append(button('删除此自定义脚本', () => { dlg.close(); promptDeleteCustom(row); }, 'quiet sm danger'));
    }
    if (!dlg.open) dlg.showModal();
  }

  $('close-manage')?.addEventListener('click', () => $('manage-dialog').close());

  function openPublish(target, rollback = false) {
    if (busy || !recommendationState) return;
    const current = recommendationState.current || {};
    publishTarget = { target, rollback, expectedReleaseId: current.releaseId || '' };
    $('publish-target').textContent = `${current.originalName || '未发布'} → ${rollback ? target.originalName : target.name} · ${(rollback ? target.scriptSha256 : target.sha256).slice(0, 12)}`;
    const platforms = target.platforms || {};
    $('publish-health').textContent = rollback
      ? '将归档的历史版本作为一次新发布。历史检测可能已过期。'
      : Object.keys(platforms).length
        ? ['qq', 'netease'].map(p => {
          const h = platforms[p];
          return !h
            ? `${platformName(p)}：未检测`
            : `${platformName(p)}：${h.Recognized} 资源可识别，${h.Short} 疑似短资源，${h.Failed} 失败${h.Limited ? `（其中 ${h.Limited} 项涉及检测限制）` : ''}，${h.Unverified} 资源未验证，${h.Unsupported} 不支持，${h.Canceled || 0} 已取消${h.SuspectedEncrypted ? `；未验证中 ${h.SuspectedEncrypted} 项疑似加密` : ''}${h.Duplicate ? `；其中 ${h.Duplicate} 项重复资源，需核对` : ''}${h.Stale ? '（已过期）' : ''}`;
        }).join('；')
        : '此版本尚无匹配检测记录。发布不会自动验证客户端可播放性。';
    $('publish-note').value = '';
    $('publish-error').textContent = '';
    $('publish-dialog').showModal();
  }

  $('close-publish').addEventListener('click', () => $('publish-dialog').close());
  $('publish-form').addEventListener('submit', async event => {
    event.preventDefault();
    if (!publishTarget || busy) return;
    busy = true;
    const submit = event.currentTarget.querySelector('[type=submit]');
    submit.disabled = true;
    try {
      const { target, rollback, expectedReleaseId } = publishTarget;
      const body = {
        expectedReleaseId,
        sha256: rollback ? target.scriptSha256 : target.sha256,
        note: $('publish-note').value.trim(),
        ...(rollback ? { fromReleaseId: target.releaseId } : { generation: target.generation, path: target.path }),
      };
      const data = await api('/admin/source-recommendations', { method: 'POST', body: JSON.stringify(body) });
      $('publish-dialog').close();
      notice(data.reused ? '当前已推荐该版本' : '推荐已发布，客户端启动检查时可获取此版本');
      await refresh();
    } catch (e) {
      $('publish-error').textContent = e.status === 409 ? '推荐或音源版本已变化，请关闭此窗口后重新选择并确认。' : e.message;
      if (e.status === 409) await refresh();
    } finally {
      busy = false;
      submit.disabled = false;
      renderSources();
    }
  });

  async function start(path = '') {
    await action(async () => {
      const data = await api('/admin/source-checks/runs', { method: 'POST', body: JSON.stringify({ path, platform: $('platform').value }) });
      notice(data.reused ? '已显示正在运行的相同检测任务' : '检测已开始，关闭页面后仍会继续');
      await refresh();
    });
  }

  async function mutateSample(id, body, method = 'PATCH') {
    await action(async () => {
      const data = await api('/admin/source-checks/samples/' + encodeURIComponent(id), {
        method,
        body: JSON.stringify({ expectedVersion: sampleVersion, ...body }),
      });
      samples = data.samples || [];
      sampleVersion = data.version;
      renderSamples();
      notice('测试歌曲已更新，下次检测使用新样例');
      await refresh();
    });
  }

  function renderSamples() {
    $('sample-rows').replaceChildren();
    $('sample-empty').hidden = samples.length > 0;
    $('sample-count').textContent = samples.filter(x => x.enabled).length;
    for (const sample of samples) {
      const tr = node('tr');
      const name = node('td');
      name.append(node('div', sample.title, 'source-name'), node('div', `${sample.musicInfo?.artist || ''} · ${sample.trackId}`, 'subtext'));
      tr.append(name, node('td', platformName(sample.platform)), node('td', duration(sample.expectedDurationMs), 'mono'));

      const state = node('td');
      const label = node('label', null, 'switch-label');
      const toggle = node('input');
      toggle.type = 'checkbox';
      toggle.checked = sample.enabled;
      toggle.setAttribute?.('aria-label', `${sample.enabled ? '停用' : '启用'} ${sample.title}`);
      toggle.addEventListener('change', () => {
        const enabled = toggle.checked;
        toggle.checked = sample.enabled;
        mutateSample(sample.id, { enabled });
      });
      label.append(toggle, node('span', sample.enabled ? '已启用' : '已停用'));
      state.append(label);
      tr.append(state);

      const ops = node('td');
      const group = node('div', null, 'actions');
      group.append(
        button('刷新详情', () => mutateSample(sample.id, { action: 'refresh' }), 'secondary sm'),
        button('删除', () => askConfirm({
          title: '删除测试歌曲',
          message: `确定删除测试歌曲“${sample.title}”吗？已有历史检测报告不受影响。`,
          okText: '确认删除',
          onConfirm: () => mutateSample(sample.id, {}, 'DELETE'),
        }), 'quiet sm danger'),
      );
      ops.append(group);
      tr.append(ops);
      $('sample-rows').append(tr);
    }
    if (overview) renderSources();
  }

  /* Detection Report Rendering (with Filter Pills & Multi-script Grouping) */
  function renderSongSummary(report) {
    const section = node('section', null, 'task-card');
    section.append(node('h3', '按歌曲比较'));
    for (const sample of report.samples || []) {
      const results = report.results.filter(r => r.sampleId === sample.id);
      if (!results.length) continue;
      const positives = results.filter(r => resultOutcome(r) === 'recognized_audio' && !r.resource?.duplicateSampleIds?.length);
      const failures = results.filter(r => resultOutcome(r) === 'failed');
      section.append(node('p', `${sample.title} · ${platformName(sample.platform)}：${positives.length}/${results.length} 个脚本资源符合检查条件${failures.length > 1 ? ' · 多个脚本共同失败，不单首否决整个渠道' : ''}`, 'small'));
    }
    $('report-results').append(section);
  }

  function matchesReportFilter(result) {
    const out = resultOutcome(result);
    const hasSuspect = out === 'suspected_short_resource'
      || out === 'suspected_promo_audio'
      || Boolean(result.resource?.duplicateSampleIds?.length)
      || result.resource?.reasonCode === 'suspected_encrypted_resource';
    switch (reportFilter) {
      case 'ok': return out === 'recognized_audio' && !result.resource?.duplicateSampleIds?.length;
      case 'failed': return out === 'failed';
      case 'suspect': return hasSuspect;
      default: return true;
    }
  }

  function buildResultCard(result, report) {
    const sample = (report.samples || []).find(x => x.id === result.sampleId);
    const card = node('details', null, 'result-card');
    card.open = true;
    card.append(node('summary', `${sample?.title || result.sampleId} · ${platformName(result.platform)} · ${result.scriptPath}`));

    const meta = node('div', null, 'result-meta');
    const init = ({ ok: '初始化成功', failed: '初始化失败', unsupported: '不支持', not_run: '未初始化' })[result.initialization] || result.initialization;
    const resolve = ({ ok: '已取得地址', failed: '解析失败', timeout: '解析超时', canceled: '已取消', not_run: '未解析' })[result.resolution] || result.resolution;
    const resource = ({ not_run: '资源未执行', recognized_audio: '资源结构可识别', invalid: '非音频资源', unreachable: '资源访问失败', unverified: '资源未验证' })[result.resource?.status] || result.resource?.status;
    if (result.outcome) {
      const cls = result.outcome === 'failed' || result.outcome === 'suspected_promo_audio' ? 'bad'
        : result.outcome === 'suspected_short_resource' ? 'warn'
        : result.outcome === 'recognized_audio' ? 'good' : '';
      meta.append(node('span', outcomeName(result.outcome), `badge ${cls}`.trim()));
    }
    meta.append(node('span', init, 'badge'), node('span', resolve, 'badge'), node('span', resource, 'badge'));
    if (result.resource?.assessment === 'suspected_short_resource' && !result.outcome) {
      meta.append(node('span', '疑似短音频', 'badge warn'));
    }
    card.append(
      meta,
      node('p', `总耗时 ${result.elapsedMs} ms · 初始化 ${result.loadMs ?? '—'} ms · 解析 ${result.resolveMs ?? '—'} ms · 资源 ${result.resource?.elapsedMs ?? '—'} ms`, 'muted small'),
      node('p', `预期时长 ${duration(sample?.expectedDurationMs)} · 资源时长 ${duration(result.resource?.durationMs)} · ${durationMethod(result.resource?.durationMethod)}`, 'muted small'),
    );

    if (result.failureStage) {
      card.append(node('p', `失败阶段：${stageName(result.failureStage)} · 归因：${originName(result.failureOrigin) || '未确定'}`, 'small'));
    } else if (result.failureOrigin) {
      card.append(node('p', `检查归因：${originName(result.failureOrigin)}`, 'small'));
    }
    for (const issue of result.probeIssues || []) {
      card.append(node('p', `检测限制：${issue}`, 'warning small'));
    }
    if (result.resource?.status !== 'not_run' && result.resolution === 'ok') {
      const r = result.resource;
      card.append(node('div', `资源 ${r.host || '—'}${r.finalHost && r.finalHost !== r.host ? ' → ' + r.finalHost : ''} · HTTP ${r.httpStatus || '—'} · ${r.contentType || '类型未记录'} · 已读 ${r.bytes ?? 0} bytes${r.contentLength > 0 ? '／响应 ' + r.contentLength + ' bytes' : ''}${r.readLimit ? ' · 已达采样上限' : ''}`, 'resource-evidence'));
      card.append(node('div', `格式 ${r.format || '未识别'} · 编码 ${r.codec || '未确定'} · 特征 ${r.signature || '旧版未记录'}${r.contentRange ? ' · Range ' + r.contentRange : ''}`, 'resource-evidence'));
      if (r.extension || r.headerHex) {
        card.append(node('div', `资源后缀 ${r.extension || '未记录'}${r.headerHex ? ' · 文件头 ' + r.headerHex : ''}`, 'resource-evidence'));
      }
      card.append(node('p', `格式：${r.status === 'recognized_audio' ? '结构已识别' : '未确认'} · 时长：${durationAssessment(r)} · 解码：未执行`, 'small'));
      if (r.duplicateSampleIds?.length) {
        const names = r.duplicateSampleIds.map(id => (report.samples || []).find(s => s.id === id)?.title || id);
        const dupLabel = r.duplicateBy === 'payload_sha256' ? '相同音频片段（PayloadSHA256 一致）' : '相同完整文件（SHA256 一致）';
        card.append(node('p', `重复资源：与 ${names.join('、')} 返回${dupLabel}，请核对歌曲内容。`, 'warning small'));
      }
      if (r.sha256) card.append(node('div', '完整资源 SHA256 ' + r.sha256, 'subtext'));
      if (r.payloadSha256) card.append(node('div', '音频片段 PayloadSHA256 ' + r.payloadSha256, 'subtext'));
      if (r.reasonCode) card.append(node('div', `资源判定：${resourceReasonName(r.reasonCode)}（${r.reasonCode}）`, 'subtext'));
    }
    if (result.runId) card.append(node('p', `检测批次 ${result.runId}`, 'subtext'));
    if (result.reason) card.append(node('pre', result.reason));
    card.append(node('p', `脚本 ${result.scriptSha256} · 检测器 ${result.probeVersion}`, 'subtext'));
    for (const req of result.http || []) {
      card.append(node('div', `${req.method || ''} ${req.host || ''} · HTTP ${req.status ?? '—'} · ${req.elapsedMs} ms${req.businessMessage ? ' · ' + req.businessMessage : ''}${req.error ? ' · ' + req.error : ''}`, 'http-line'));
    }
    return card;
  }

  function renderLoadedReport() {
    if (!loadedReportPayload) return;
    const { data, path, evidence } = loadedReportPayload;
    const report = data.report;
    $('report-meta').textContent = evidence
      ? `${platformName(evidence.platform)} · ${report.results.length} 项检测依据`
      : `${stateName(report.state)} · ${report.completed}/${report.planned} · ${date(report.startedAt)} · ${report.probeVersion || '旧版检测器'}`;
    $('report-results').replaceChildren();

    if (data.currentProbeVersion && report.probeVersion !== data.currentProbeVersion) {
      $('report-results').append(node('p', '旧版报告：保留当时的结果与证据，不参与当前版本的音源汇总。请重新检测获取新版结果。', 'warning'));
    }
    if (report.error) $('report-results').append(node('p', report.error, 'error'));

    const visibleResults = (report.results || []).filter(x => !path || x.scriptPath === path);
    if (visibleResults.length) $('report-results').append(reportSummary(visibleResults));
    if (!path && visibleResults.length) renderSongSummary(report);

    const filtered = visibleResults.filter(matchesReportFilter);
    const distinctScripts = new Set(visibleResults.map(x => x.scriptPath));

    if (!visibleResults.length) {
      $('report-results').append(node('p', '任务正在准备，稍后刷新查看结果。', 'muted'));
      return;
    }
    if (!filtered.length) {
      $('report-results').append(node('p', '当前筛选条件下没有匹配项。', 'empty'));
      return;
    }

    // Group by script when viewing a multi-script batch report to avoid flooding DOM
    if (!path && distinctScripts.size > 1) {
      const groupControls = node('div', null, 'actions');
      groupControls.append(button(expandAllGroups ? '全部折叠' : '全部展开', () => {
        expandAllGroups = !expandAllGroups;
        renderLoadedReport();
      }, 'quiet sm'));
      $('report-results').append(groupControls);

      const byScript = new Map();
      for (const item of filtered) {
        if (!byScript.has(item.scriptPath)) byScript.set(item.scriptPath, []);
        byScript.get(item.scriptPath).push(item);
      }
      for (const [scriptPath, items] of byScript) {
        const group = node('details', null, 'script-group');
        group.open = expandAllGroups || reportFilter !== 'all';
        const sum = node('summary');
        const okCount = items.filter(r => resultOutcome(r) === 'recognized_audio' && !r.resource?.duplicateSampleIds?.length).length;
        const failCount = items.filter(r => resultOutcome(r) === 'failed').length;
        const badges = node('div', null, 'actions');
        if (okCount) badges.append(node('span', `${okCount} 通过`, 'badge good'));
        if (failCount) badges.append(node('span', `${failCount} 失败`, 'badge bad'));
        badges.append(node('span', `共 ${items.length} 项`, 'badge'));
        sum.append(node('span', scriptPath), badges);
        const body = node('div', null, 'script-group-body');
        for (const result of items) body.append(buildResultCard(result, report));
        group.append(sum, body);
        $('report-results').append(group);
      }
      return;
    }

    for (const result of filtered) {
      $('report-results').append(buildResultCard(result, report));
    }
  }

  async function readEvidence(path, evidence) {
    const { platform, hash, refs } = evidence;
    const sampleMap = new Map(), results = [];
    for (const runId of new Set(refs.map(ref => ref.runId))) {
      const data = await api('/admin/source-checks/runs/' + encodeURIComponent(runId) + '?path=' + encodeURIComponent(path));
      const report = data.report;
      for (const sample of report.samples || []) sampleMap.set(sample.id, sample);
      for (const ref of refs.filter(item => item.runId === runId)) {
        const match = report.results.find(x => x.platform === platform && x.scriptSha256 === hash && x.sampleId === ref.sampleId);
        if (!match) throw Error('引用的报告已变化，请刷新总览后重试。');
        results.push({ ...match, runId });
      }
    }
    return { report: { samples: [...sampleMap.values()], results } };
  }

  function setReportFilter(next) {
    reportFilter = next;
    for (const child of $('report-filters').children || []) {
      const val = child.dataset ? child.dataset.rfilter : child.getAttribute?.('data-rfilter');
      if (val) child.classList.toggle('is-active', val === next);
    }
    renderLoadedReport();
  }

  async function showReport(id, path = '', evidence = null) {
    const isSame = selectedReport === id && selectedPath === path;
    const sequence = ++reportSequence;
    selectedEvidence = evidence;
    selectedReport = id;
    selectedPath = path;
    if (!isSame) {
      reportFilter = 'all';
      expandAllGroups = false;
      for (const child of $('report-filters').children || []) {
        const val = child.dataset ? child.dataset.rfilter : child.getAttribute?.('data-rfilter');
        if (val) child.classList.toggle('is-active', val === 'all');
      }
    }
    $('report-title').textContent = path ? `音源检测详情 · ${path}` : '检测报告';
    $('report-results').replaceChildren(node('p', '正在加载…', 'muted'));
    if (!$('report-dialog').open) $('report-dialog').showModal();
    try {
      const data = evidence
        ? await readEvidence(path, evidence)
        : await api('/admin/source-checks/runs/' + encodeURIComponent(id) + (path ? '?path=' + encodeURIComponent(path) : ''));
      if (sequence !== reportSequence || selectedReport !== id || selectedPath !== path) return;
      loadedReportPayload = { data, path, evidence };
      renderLoadedReport();
    } catch (e) {
      if (sequence !== reportSequence || selectedReport !== id || selectedPath !== path) return;
      $('report-results').replaceChildren(node('p', evidence && e.status === 404 ? '引用的报告已清理，请刷新总览。' : e.message, 'error'));
    }
  }

  /* Event Bindings */
  $('filter-pills').addEventListener('click', event => {
    const btn = event.target?.closest ? event.target.closest('[data-filter]') : event.target;
    const next = btn?.dataset?.filter;
    if (!next) return;
    sourceFilter = next;
    for (const child of $('filter-pills').children || []) {
      child.classList.toggle('is-active', child.dataset?.filter === next);
    }
    renderSources();
  });

  $('report-filters').addEventListener('click', event => {
    const btn = event.target?.closest ? event.target.closest('[data-rfilter]') : event.target;
    const next = btn?.dataset?.rfilter;
    if (next) setReportFilter(next);
  });

  $('sort-order').addEventListener('change', renderSources);

  $('login-form').addEventListener('submit', async event => {
    event.preventDefault();
    const submit = event.currentTarget.querySelector('button');
    submit.disabled = true;
    $('login-error').textContent = '';
    try {
      const data = await api('/auth/login', {
        method: 'POST',
        body: JSON.stringify({ account: $('account').value.trim(), password: $('password').value }),
      });
      token = data.data.token;
      await openSession(data.data.username);
    } catch (e) {
      logout();
      $('login-error').textContent = e.message;
    } finally {
      submit.disabled = false;
    }
  });

  $('sample-form').addEventListener('submit', event => {
    event.preventDefault();
    action(async () => {
      const submit = $('sample-form').querySelector('button');
      submit.disabled = true;
      submit.textContent = '正在获取详情…';
      try {
        const data = await api('/admin/source-checks/samples', {
          method: 'POST',
          body: JSON.stringify({ platform: $('sample-platform').value, trackId: $('track-id').value.trim(), expectedVersion: sampleVersion }),
        });
        samples = data.samples || [];
        sampleVersion = data.version;
        $('track-id').value = '';
        renderSamples();
        notice('已添加测试歌曲');
        await refresh();
      } finally {
        submit.disabled = false;
        submit.textContent = '获取详情并添加';
      }
    });
  });

  $('sample-platform').addEventListener('change', () => {
    $('track-id').placeholder = $('sample-platform').value === 'qq' ? '例如 002X3Bu82FiBhb' : '例如 186016';
  });

  $('logout').addEventListener('click', logout);
  $('refresh').addEventListener('click', () => action(async () => {
    sampleVersion = '';
    await refresh();
    notice('状态已刷新');
  }));
  $('search').addEventListener('input', renderSources);
  $('check-all').addEventListener('click', () => start());

  $('cancel-task').addEventListener('click', () => action(async () => {
    const id = overview?.activeRunId || activeAutoRunId();
    if (!id) return;
    await api('/admin/source-checks/runs/' + encodeURIComponent(id) + '/cancel', { method: 'POST' });
    notice('已请求取消，正在回收检测任务');
    $('cancel-task').disabled = true;
    await refresh();
  }));
  $('task-detail').addEventListener('click', () => {
    const id = overview?.activeRunId || activeAutoRunId();
    if (id) showReport(id);
  });
  $('close-report').addEventListener('click', () => {
    $('report-dialog').close();
    selectedReport = '';
  });
  $('refresh-report').addEventListener('click', () => {
    if (selectedReport) showReport(selectedReport, selectedPath, selectedEvidence);
  });

  const tabItems = ['sources', 'runs', 'samples'];
  function tab(name) {
    for (const item of tabItems) {
      const selected = item === name;
      const btn = $('tab-' + item);
      const panel = $(item + '-panel');
      if (btn) {
        btn.setAttribute?.('aria-selected', String(selected));
        btn.tabIndex = selected ? 0 : -1;
      }
      if (panel) panel.hidden = !selected;
    }
  }
  for (let idx = 0; idx < tabItems.length; idx++) {
    const name = tabItems[idx];
    const btn = $('tab-' + name);
    if (!btn) continue;
    btn.addEventListener('click', () => tab(name));
    btn.addEventListener('keydown', event => {
      if (event.key === 'ArrowLeft' || event.key === 'ArrowRight') {
        event.preventDefault();
        const delta = event.key === 'ArrowRight' ? 1 : -1;
        const other = tabItems[(idx + delta + tabItems.length) % tabItems.length];
        tab(other);
        $('tab-' + other)?.focus?.();
      }
    });
  }

  document.addEventListener('visibilitychange', () => {
    clearTimeout(timer);
    if (!document.hidden && token) refresh();
  });
  restoreSession();
})();
