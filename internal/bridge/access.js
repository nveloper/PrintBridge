// Adds the "administration lock" switch to the CUPS Administration page.
(function () {
  var body = document.querySelector('.cups-body');
  if (!body) return;
  var ko = (navigator.language || '').toLowerCase().indexOf('ko') === 0;
  var T = ko ? {
    title: '관리 잠금',
    desc: '켜면 프린터 추가·삭제·수정과 서버 설정 변경에 로그인이 필요합니다. 인쇄, 프린터 일시정지·재개, 작업 취소, 스캔은 항상 로그인 없이 됩니다.',
    on: '잠김: 관리 작업에 로그인 필요', off: '열림: 모든 작업을 로그인 없이',
    saving: '적용 중입니다. 인쇄 서버가 설정을 다시 읽습니다…', failed: '변경하지 못했습니다: ', login: '로그인이 필요합니다.'
  } : {
    title: 'Administration lock',
    desc: 'When on, adding, deleting and modifying printers and changing server settings need a login. Printing, pausing and resuming printers, cancelling jobs and scanning never do.',
    on: 'Locked: administration needs a login', off: 'Open: everything works without a login',
    saving: 'Applying. The print server is reloading its configuration…', failed: 'Could not change it: ', login: 'Login required.'
  };

  var css = document.createElement('style');
  css.textContent =
    '.pb-access{margin:32px 0 0;padding:20px;word-break:keep-all;border-radius:var(--r-md,12px);background:var(--page,#eee)}' +
    '.pb-access h2{margin:0 0 4px}.pb-access p{margin:4px 0 12px;color:var(--on-surface-variant,#444);font-size:14px}' +
    '.pb-switch{display:flex;align-items:center;gap:12px;cursor:pointer;font-weight:500}' +
    '.pb-switch input{position:absolute;opacity:0;width:52px;height:32px;margin:0;cursor:pointer}' +
    '.pb-switch i{flex:none;width:52px;height:32px;border-radius:999px;border:2px solid var(--outline,#888);background:var(--field,#ddd);position:relative;transition:background-color .16s,border-color .16s}' +
    '.pb-switch i::after{content:"";position:absolute;top:6px;left:6px;width:16px;height:16px;border-radius:50%;background:var(--outline,#888);transition:transform .22s cubic-bezier(.34,1.18,.64,1),background-color .16s}' +
    '.pb-switch input:checked+i{background:var(--primary,#634b9f);border-color:var(--primary,#634b9f)}' +
    '.pb-switch input:checked+i::after{transform:translateX(20px) scale(1.5);background:var(--on-primary,#fff)}' +
    '.pb-switch input:focus-visible+i{outline:2px solid var(--primary,#634b9f);outline-offset:2px}' +
    '.pb-switch input:disabled+i{opacity:.5}.pb-access .pb-msg{min-height:20px;margin:12px 0 0;font-size:13px}' +
    '@media (prefers-reduced-motion:reduce){.pb-switch i,.pb-switch i::after{transition:none}}';
  document.head.appendChild(css);

  var box = document.createElement('div');
  box.className = 'pb-access';
  box.innerHTML = '<h2 class="title"></h2><p></p><label class="pb-switch"><input type="checkbox" role="switch"><i></i><span></span></label><p class="pb-msg" role="status"></p>';
  box.querySelector('h2').textContent = T.title;
  box.querySelector('p').textContent = T.desc;
  var input = box.querySelector('input'), label = box.querySelector('span'), msg = box.querySelector('.pb-msg');
  body.appendChild(box);

  function show(locked) { input.checked = locked; label.textContent = locked ? T.on : T.off; }
  function load() {
    return fetch('/.printbridge/access').then(function (r) { return r.json(); }).then(function (s) { show(!!s.locked); input.disabled = false; });
  }
  input.disabled = true;
  load().catch(function () {});

  input.onchange = function () {
    var want = input.checked;
    input.disabled = true;
    msg.textContent = T.saving;
    fetch('/.printbridge/access', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-PrintBridge': '1' },
      body: JSON.stringify({ locked: want })
    }).then(function (r) {
      if (r.ok) return;
      return r.text().then(function (t) { throw new Error(r.status === 401 ? T.login : t); });
    }).then(function () {
      // cupsd restarts itself after a configuration change.
      setTimeout(function () { load().then(function () { msg.textContent = ''; }).catch(function () { show(want); input.disabled = false; msg.textContent = ''; }); }, 2500);
    }).catch(function (e) {
      show(!want); input.disabled = false;
      msg.textContent = T.failed + e.message;
    });
  };
})();
