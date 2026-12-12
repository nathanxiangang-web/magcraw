(function () {
  'use strict';

  var STATE_TEXT = {
    idle: '空闲',
    running: '运行中',
    stopped: '已停止',
    done: '已完成',
    error: '出错'
  };

  var STAGE_TEXT = {
    hot: '抓取热榜',
    list: '抓取列表页',
    detail: '抓取详情页',
    '': '—'
  };

  var ERROR_TEXT = {
    no_keywords: '请填写关键词，或给出热榜条数',
    bad_limit: '条数上限需在 1–24 之间',
    bad_hot: '热榜条数需在 1–50 之间',
    unauthorized: '登录已失效，请刷新页面重新登录',
    rate_limited: '请求过于频繁，请稍后重试',
    job_running: '已有任务正在运行，请先停止',
    bad_request: '请求格式有误'
  };

  var els = {
    form: document.getElementById('submit-form'),
    keywords: document.getElementById('keywords-input'),
    hot: document.getElementById('hot-input'),
    limit: document.getElementById('limit-input'),
    submit: document.getElementById('job-submit'),
    stop: document.getElementById('job-stop'),
    formError: document.getElementById('form-error'),
    state: document.getElementById('progress-state'),
    stage: document.getElementById('progress-stage'),
    keyword: document.getElementById('progress-keyword'),
    done: document.getElementById('progress-done'),
    total: document.getElementById('progress-total'),
    delay: document.getElementById('progress-delay'),
    note: document.getElementById('progress-note'),
    summary: document.getElementById('result-summary'),
    columns: document.querySelectorAll('#result-table thead th'),
    body: document.getElementById('result-body'),
    empty: document.getElementById('result-empty'),
    copyAll: document.getElementById('copy-all'),
    exportJson: document.getElementById('export-json'),
    exportCsv: document.getElementById('export-csv')
  };

  var items = [];
  var jobId = '';
  var source = null;
  var running = false;
  var timer = null;
  var seen = new Set();

  function showError(message) {
    els.formError.textContent = message;
    els.formError.hidden = !message;
  }

  function setRunning(isRunning) {
    running = isRunning;
    els.submit.disabled = isRunning;
    els.stop.disabled = !isRunning || !jobId;
    els.submit.textContent = isRunning ? '抓取中…' : '开始抓取';
  }

  function setState(state) {
    var text = STATE_TEXT[state] || state || '—';
    els.state.textContent = text;
    els.state.setAttribute('data-state', state || 'idle');
  }

  function clearDelay() {
    window.clearInterval(timer);
    timer = null;
    els.delay.textContent = '—';
  }

  function setDelay(seconds, reason) {
    clearDelay();
    var end = Date.now() + seconds * 1000;
    var suffix = reason === 'backoff' ? '（上游要求等待）' : reason === 'retry' ? '（重试）' : '';
    function tick() {
      var left = (end - Date.now()) / 1000;
      if (left <= 0) {
        clearDelay();
        els.delay.textContent = '请求中…';
        return;
      }
      els.delay.textContent = left.toFixed(1) + ' 秒' + suffix;
    }
    timer = window.setInterval(tick, 100);
    tick();
  }

  function selectJob(id) {
    if (jobId === id) {
      return;
    }
    jobId = id;
    items = [];
    seen.clear();
    els.body.textContent = '';
    els.keyword.textContent = '—';
    els.stage.textContent = '—';
    els.done.textContent = '0';
    clearDelay();
    setNote('');
    updateSummary();
  }

  function setNote(note) {
    els.note.textContent = note || '';
    els.note.hidden = !note;
  }

  function updateSummary() {
    els.summary.textContent = '共 ' + items.length + ' 条';
    els.empty.hidden = items.length > 0;
    var disabled = items.length === 0;
    els.copyAll.disabled = disabled;
    els.exportJson.classList.toggle('cs-button--disabled', disabled);
    els.exportCsv.classList.toggle('cs-button--disabled', disabled);
  }

  function cell(row, text, className) {
    var td = document.createElement('td');
    td.textContent = text === undefined || text === null || text === '' ? '—' : String(text);
    if (className) {
      td.className = className;
    }
    td.dataset.label = els.columns[row.cells.length].textContent;
    row.appendChild(td);
    return td;
  }

  function renderItem(item) {
    var row = document.createElement('tr');
    cell(row, item.keyword);
    cell(row, item.title, 'cs-table__title');
    cell(row, item.filename, 'cs-table__mono');
    cell(row, item.list_size);
    cell(row, item.size);
    cell(row, item.date, 'cs-table__mono');
    cell(row, item.btih, 'cs-table__mono');

    var magnetCell = cell(row, '', 'cs-table__magnet');
    magnetCell.textContent = '';
    var copy = document.createElement('button');
    copy.type = 'button';
    copy.className = 'cs-button cs-button--tiny';
    copy.textContent = '复制';
    copy.addEventListener('click', function () {
      copyText(item.magnet, copy);
    });
    magnetCell.appendChild(copy);

    els.body.appendChild(row);
  }

  function appendItem(item) {
    if (!item || !item.magnet) {
      return;
    }
    var key = item.btih || item.magnet;
    if (seen.has(key)) {
      return;
    }
    seen.add(key);
    items.push(item);
    renderItem(item);
    els.done.textContent = String(items.length);
    updateSummary();
  }

  function copyText(text, trigger) {
    function done() {
      if (!trigger) {
        return;
      }
      var original = trigger.textContent;
      trigger.textContent = '已复制';
      window.setTimeout(function () {
        trigger.textContent = original;
      }, 1200);
    }

    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(done, function () {
        if (legacyCopy(text)) done();
      });
      return;
    }
    if (legacyCopy(text)) done();
  }

  function legacyCopy(text) {
    var area = document.createElement('textarea');
    area.value = text;
    area.setAttribute('readonly', 'readonly');
    area.style.position = 'fixed';
    area.style.top = '-1000px';
    document.body.appendChild(area);
    area.select();
    try {
      if (document.execCommand('copy')) return true;
    } catch (err) {
      // Some browsers disable programmatic access to the clipboard.
    } finally {
      document.body.removeChild(area);
    }
    showError('复制失败，请允许剪贴板访问或导出结果');
    return false;
  }

  function handleStatus(data) {
    selectJob(data.job_id || '');
    if (data.state !== 'running') clearDelay();
    setState(data.state);
    els.stage.textContent = STAGE_TEXT[data.stage] || data.stage || '—';
    els.keyword.textContent = data.keyword || '—';
    els.done.textContent = String(data.done || 0);
    els.total.textContent = String(data.total || 0);
    setNote(data.note);
    setRunning(data.state === 'running');
  }

  function handleDone(data) {
    if (data.job_id !== jobId) return;
    setState(data.state || 'done');
    clearDelay();
    if (typeof data.count === 'number') {
      els.done.textContent = String(data.count);
    }
    if (typeof data.total === 'number') {
      els.total.textContent = String(data.total);
    }
    setRunning(false);
  }

  function connect() {
    if (source) {
      return;
    }
    source = new EventSource('/api/events');

    source.addEventListener('status', function (event) {
      handleStatus(JSON.parse(event.data));
    });

    source.addEventListener('delay', function (event) {
      var data = JSON.parse(event.data);
      setDelay(Number(data.seconds) || 0, data.reason);
    });

    source.addEventListener('snapshot', function (event) {
      var data = JSON.parse(event.data);
      if (data.job_id === jobId) data.items.forEach(appendItem);
    });

    source.addEventListener('item', function (event) {
      appendItem(JSON.parse(event.data));
    });

    source.addEventListener('done', function (event) {
      handleDone(JSON.parse(event.data));
    });

    source.onerror = function () {
      clearDelay();
      setNote('实时连接中断，正在重连…');
    };
  }

  function parseKeywords(raw) {
    return raw
      .split(/[\n,，、;；]+/)
      .map(function (part) {
        return part.trim();
      })
      .filter(function (part) {
        return part.length > 0;
      });
  }

  function submitJob(event) {
    event.preventDefault();
    showError('');

    var keywords = parseKeywords(els.keywords.value);
    var hot = Number(els.hot.value) || 0;
    var limit = Number(els.limit.value) || 0;
    if (!keywords.length && (!Number.isInteger(hot) || hot < 1 || hot > 50)) {
      showError(ERROR_TEXT.bad_hot);
      return;
    }
    if (!Number.isInteger(limit) || limit < 1 || limit > 24) {
      showError(ERROR_TEXT.bad_limit);
      return;
    }
    var payload = {
      keywords: keywords,
      hot: keywords.length > 0 ? 0 : hot,
      limit: limit,
      detail: true
    };

    els.submit.disabled = true;

    fetch('/api/job', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    })
      .then(function (response) {
        return response.json().catch(function () {
          return {};
        }).then(function (body) {
          return { status: response.status, body: body };
        });
      })
      .then(function (result) {
        if (result.status === 201 || result.status === 409) {
          // The first status/delay event can arrive before the POST response.
          if (result.body.job_id !== jobId) {
            selectJob(result.body.job_id);
            setState('running');
            setRunning(true);
          } else {
            setRunning(running);
          }
          if (result.status === 409) showError(ERROR_TEXT.job_running);
          return;
        }
        showError(ERROR_TEXT[result.body.error] || '提交失败（HTTP ' + result.status + '）');
        setRunning(running);
      })
      .catch(function () {
        showError('提交失败，请检查服务是否可用');
        setRunning(running);
      });
  }

  function stopJob() {
    if (!jobId) {
      return;
    }
    els.stop.disabled = true;
    var stopping = jobId;
    fetch('/api/job/' + encodeURIComponent(stopping) + '/stop', { method: 'POST' })
      .then(function (response) {
        return response.json();
      })
      .then(function (body) {
        if (jobId !== stopping) return;
        if (body.error) {
          showError(ERROR_TEXT[body.error] || '停止请求失败，请重试');
          setRunning(running);
        } else if (!body.stopped) {
          setRunning(false);
        }
      })
      .catch(function () {
        if (jobId !== stopping) return;
        setRunning(running);
        showError('停止请求失败，请重试');
      });
  }

  function updateMode() {
    els.hot.disabled = parseKeywords(els.keywords.value).length > 0;
  }

  els.keywords.addEventListener('input', updateMode);
  updateMode();
  els.form.addEventListener('submit', submitJob);
  els.stop.addEventListener('click', stopJob);
  els.copyAll.addEventListener('click', function () {
    var magnets = items.map(function (item) {
      return item.magnet;
    });
    if (magnets.length === 0) {
      return;
    }
    copyText(magnets.join('\n'), els.copyAll);
  });

  updateSummary();
  connect();
})();