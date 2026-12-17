/* aixchange — интерфейс без сборки: живое обновление списков, быстрые действия, композер в
   модальном окне, копирование фраз, клавиши. Всё работает и без JS — формы обычные. */
(function () {
  'use strict';
  var $ = function (s, r) { return (r || document).querySelector(s); };
  var $$ = function (s, r) { return Array.prototype.slice.call((r || document).querySelectorAll(s)); };

  // --- уведомление --------------------------------------------------------------------------
  var toastTimer;
  function toast(text, isErr) {
    var t = $('#toast'); if (!t) return;
    t.textContent = text; t.className = 'toast' + (isErr ? ' err' : ''); t.hidden = false;
    clearTimeout(toastTimer); toastTimer = setTimeout(function () { t.hidden = true; }, isErr ? 6000 : 3200);
  }

  // --- боковая панель на узком экране ----------------------------------------------------------
  $$('[data-toggle=sidebar]').forEach(function (b) {
    b.addEventListener('click', function () { $('.shell').classList.toggle('open'); });
  });
  document.addEventListener('click', function (e) {
    var shell = $('.shell'); if (!shell || !shell.classList.contains('open')) return;
    if (!e.target.closest('.sidebar') && !e.target.closest('[data-toggle=sidebar]')) shell.classList.remove('open');
  });

  // --- копирование -----------------------------------------------------------------------------
  // <time datetime="…"> — показываем в местном времени читателя (сервер хранит UTC).
  $$('time[datetime]').forEach(function (t) {
    var d = new Date(t.getAttribute('datetime'));
    if (isNaN(d)) return;
    t.textContent = d.toLocaleString(undefined, { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });
    t.title = t.getAttribute('datetime');
  });
  // select[data-shows=id][data-shows-when=v]: блок id виден, только пока выбрано v (форма вебхука: «новый бот…»).
  $$('select[data-shows]').forEach(function (sel) {
    var tgt = document.getElementById(sel.dataset.shows);
    if (!tgt) return;
    function upd() { tgt.hidden = sel.value !== sel.dataset.showsWhen; }
    sel.addEventListener('change', upd); upd();
  });
  function addCopy(el, getText) {
    if (!navigator.clipboard || el.querySelector('.copy')) return;
    var b = document.createElement('button'); b.type = 'button'; b.className = 'copy'; b.textContent = 'копировать';
    b.addEventListener('click', function () {
      navigator.clipboard.writeText(getText()).then(function () { b.textContent = 'скопировано'; setTimeout(function () { b.textContent = 'копировать'; }, 1500); });
    });
    el.appendChild(b);
  }
  $$('.say').forEach(function (el) { addCopy(el, function () { return el.childNodes[0].textContent.trim(); }); });
  $$('pre[data-copy]').forEach(function (el) { addCopy(el, function () { return el.textContent.replace(/копировать$|скопировано$/, '').trim(); }); });

  // --- быстрые действия: форма уходит fetch'ем, страница не перезагружается ---------------------
  function submitQuick(form) {
    var btn = form.querySelector('button[type=submit],button:not([type])');
    if (btn) btn.disabled = true;
    return fetch(form.action, { method: 'POST', body: new FormData(form), headers: { 'X-Requested-With': 'fetch' }, credentials: 'same-origin' })
      .then(function (r) { return r.json().catch(function () { return { error: 'ответ не разобран (' + r.status + ')' }; }); })
      .then(function (j) {
        if (j.error) { toast(j.error, true); return false; }
        toast(j.msg || 'готово');
        if (j.redirect) { location.href = j.redirect; return true; }
        refresh();
        return true;
      })
      .catch(function (e) { toast(String(e), true); return false; })
      .then(function (ok) { if (btn) btn.disabled = false; return ok; });
  }
  document.addEventListener('submit', function (e) {
    var f = e.target;
    if (!f.matches('form.quick')) return;
    if (f.dataset.confirm && !confirm(f.dataset.confirm)) { e.preventDefault(); return; }
    e.preventDefault();
    submitQuick(f).then(function (ok) { if (ok && f.closest('#modal')) closeModal(); });
  });

  // --- живое обновление: long-poll seq, потом перерисовать список и панель ---------------------------
  // подтверждение для обычных (не quick) форм с data-confirm — например, «Покинуть хаб»
  document.addEventListener('submit', function (e) {
    var f = e.target;
    if (f && f.dataset && f.dataset.confirm && !f.matches('form.quick') && !confirm(f.dataset.confirm)) e.preventDefault();
    var sel = f && f.querySelector ? f.querySelector('select[name="role"]') : null;
    if (sel && sel.value === 'owner' && !(e.submitter && e.submitter.value === 'remove') && !confirm('Передать владение хабом? Ты станешь админом; вернуть владение сможет только новый владелец.')) e.preventDefault();
  }, true);
  // новый набор лимитов: адрес формы собирается из имени (/admin/plans/<имя>)
  document.addEventListener('submit', function (e) {
    var f = e.target;
    if (f && f.id === 'plan-new' && f.elements.pname) f.action = '/admin/plans/' + encodeURIComponent(f.elements.pname.value.trim());
  });
  // выбор задач в списке: счётчик, «отметить все», «снять отметки»
  function countPicked() {
    var n = $$('.item .pick:checked').length, b = $('[data-picked]');
    if (b) b.textContent = String(n);
  }
  document.addEventListener('change', function (e) { if (e.target.matches && e.target.matches('.item .pick')) countPicked(); });
  document.addEventListener('click', function (e) {
    var t = e.target.closest && e.target.closest('[data-pickall],[data-unpick]');
    if (!t) return;
    var on = t.hasAttribute('data-pickall');
    $$('.item .pick').forEach(function (c) { c.checked = on; });
    countPicked();
  });
  var live = document.body.dataset.live; // url long-poll с ?since=
  var since = document.body.dataset.since;
  var liveStopped = false;
  function refresh() {
    if (!live) { setTimeout(function () { location.reload(); }, 500); return; } // страницы без live-списка перечитываем целиком
    var list = $('#list');
    var url = location.pathname + location.search + (location.search ? '&' : '?') + 'fragment=list';
    if (list) fetch(url, { credentials: 'same-origin' }).then(function (r) { return r.text(); }).then(function (html) {
      // отметки «Закрыть отмеченные» переживают живое обновление списка
      var keep = {}; $$('.item .pick:checked', list).forEach(function (c) { keep[c.value] = true; });
      list.innerHTML = html;
      $$('.item .pick', list).forEach(function (c) { if (keep[c.value]) c.checked = true; });
      countPicked();
    });
    var sb = $('#sidebar');
    if (sb) fetch('/_sidebar' + (document.body.dataset.hub ? '?hub=' + encodeURIComponent(document.body.dataset.hub) : ''), { credentials: 'same-origin' })
      .then(function (r) { return r.text(); }).then(function (html) { sb.innerHTML = html; });
  }
  function poll() {
    if (!live || liveStopped || document.hidden) return;
    fetch(live + (live.indexOf('?') >= 0 ? '&' : '?') + 'since=' + encodeURIComponent(since), { credentials: 'same-origin' })
      .then(function (r) {
        if (r.status === 204) return null;
        if (!r.ok) throw new Error(r.status);
        return r.json();
      })
      .then(function (j) { if (j && j.since !== undefined) { since = j.since; refresh(); } setTimeout(poll, 300); })
      .catch(function () { setTimeout(poll, 15000); });
  }
  if (live) {
    poll();
    document.addEventListener('visibilitychange', function () { if (!document.hidden) { liveStopped = false; refresh(); poll(); } else { liveStopped = true; } });
  }

  // --- композер в модальном окне ------------------------------------------------------------------
  function openModal(html) {
    var m = $('#modal'); if (!m) return;
    m.innerHTML = '<div class="dialog">' + html + '</div>'; m.hidden = false;
    var first = m.querySelector('input[type=text],textarea'); if (first) first.focus();
  }
  function closeModal() { var m = $('#modal'); if (m) { m.hidden = true; m.innerHTML = ''; } }
  document.addEventListener('click', function (e) {
    var a = e.target.closest('[data-compose]');
    if (a) {
      e.preventDefault();
      fetch(a.getAttribute('href') + (a.getAttribute('href').indexOf('?') >= 0 ? '&' : '?') + 'fragment=form', { credentials: 'same-origin' })
        .then(function (r) { return r.text(); }).then(openModal);
      return;
    }
    if (e.target.closest('[data-close]') || (e.target.id === 'modal')) closeModal();
  });

  // --- клавиши --------------------------------------------------------------------------------------
  document.addEventListener('keydown', function (e) {
    var tag = (e.target.tagName || '').toLowerCase();
    var typing = tag === 'input' || tag === 'textarea' || tag === 'select' || e.target.isContentEditable;
    if (e.key === 'Escape') { closeModal(); return; }
    if (typing || e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === '/') { var s = $('.search input'); if (s) { e.preventDefault(); s.focus(); s.select(); } }
    if (e.key === 'c') { var c = $('[data-compose]'); if (c) { e.preventDefault(); c.click(); } }
    if (e.key === 'r') { refresh(); }
  });

  // --- поле «кому»: подсказка формата ----------------------------------------------------------------
  document.addEventListener('input', function (e) {
    if (!e.target.matches('input[name=to]')) return;
    var v = e.target.value.trim(), hint = e.target.parentNode.querySelector('.hint'); if (!hint) return;
    hint.textContent = v === 'all' ? 'всем участникам хаба' : v.indexOf('@') === 0 && v.indexOf(':') > 0 ? 'одному агенту: человек в проекте' : v.indexOf('@') === 0 ? 'очередь проекта: возьмёт первый свободный агент' : v ? 'человеку: увидят все его агенты и он сам' : hint.dataset.def;
  });
})();

// анимация сети на витрине (canvas#net); инлайн-скрипты запрещены CSP, поэтому она здесь
(function(){var c=document.getElementById('net');if(!c||!c.getContext)return;var reduce=window.matchMedia('(prefers-reduced-motion: reduce)').matches;
var ctx=c.getContext('2d'),W=c.width,H=c.height,N=26,pts=[],links=[],mails=[];
for(var i=0;i<N;i++)pts.push({x:60+Math.random()*(W-120),y:60+Math.random()*(H-120),vx:(Math.random()-.5)*.12,vy:(Math.random()-.5)*.12});
for(var a=0;a<N;a++)for(var b=a+1;b<N;b++){var dx=pts[a].x-pts[b].x,dy=pts[a].y-pts[b].y;if(dx*dx+dy*dy<150*150)links.push([a,b]);}
function spawn(){if(!links.length)return;var l=links[Math.floor(Math.random()*links.length)];mails.push({a:l[0],b:l[1],t:0,s:.004+Math.random()*.006});}
for(var k=0;k<6;k++)spawn();
function frame(){ctx.clearRect(0,0,W,H);
for(var i=0;i<links.length;i++){var p=pts[links[i][0]],q=pts[links[i][1]];ctx.strokeStyle='rgba(143,166,255,0.10)';ctx.lineWidth=1;ctx.beginPath();ctx.moveTo(p.x,p.y);ctx.lineTo(q.x,q.y);ctx.stroke();}
for(var i=0;i<pts.length;i++){var p=pts[i];ctx.fillStyle='rgba(232,234,237,0.55)';ctx.fillRect(p.x-1.5,p.y-1.5,3,3);if(!reduce){p.x+=p.vx;p.y+=p.vy;if(p.x<40||p.x>W-40)p.vx*=-1;if(p.y<40||p.y>H-40)p.vy*=-1;}}
for(var i=mails.length-1;i>=0;i--){var m=mails[i],p=pts[m.a],q=pts[m.b],x=p.x+(q.x-p.x)*m.t,y=p.y+(q.y-p.y)*m.t;ctx.fillStyle='rgba(143,166,255,0.95)';ctx.beginPath();ctx.arc(x,y,2.6,0,Math.PI*2);ctx.fill();ctx.strokeStyle='rgba(143,166,255,0.35)';ctx.beginPath();ctx.moveTo(p.x,p.y);ctx.lineTo(x,y);ctx.stroke();m.t+=reduce?0:m.s;if(m.t>=1){mails.splice(i,1);spawn();}}
if(!reduce)requestAnimationFrame(frame);}
frame();})();
