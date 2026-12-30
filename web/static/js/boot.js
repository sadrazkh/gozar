// Classic script in <head>: settles language, direction and theme before the
// first paint so nothing flashes.
(function () {
  function read(key) {
    try { return localStorage.getItem(key); } catch (e) { return null; }
  }
  var root = document.documentElement;

  var lang = read('gozar.lang');
  if (lang !== 'fa' && lang !== 'en') {
    lang = '';
    var wanted = navigator.languages || [navigator.language || ''];
    for (var i = 0; i < wanted.length && !lang; i++) {
      var two = wanted[i].slice(0, 2).toLowerCase();
      if (two === 'fa' || two === 'en') lang = two;
    }
    // Neither language asked for: the server's default_lang decides later.
    if (!lang) root.dataset.langOpen = '1';
  }
  root.lang = lang || 'fa';
  root.dir = root.lang === 'fa' ? 'rtl' : 'ltr';

  var dark = matchMedia('(prefers-color-scheme: dark)');
  function theme() {
    var saved = read('gozar.theme');
    root.dataset.theme = saved === 'light' || saved === 'dark' ? saved : dark.matches ? 'dark' : 'light';
  }
  theme();
  dark.addEventListener('change', theme);
})();
