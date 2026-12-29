(function () {
  // Vue app for the UniQue Pro subscription page. The data attributes are
  // written server-side by subController.subs (subpage.html); everything the
  // page shows flows through this one bootstrap object.
  const el = document.getElementById('subscription-data');
  if (!el) return;
  const textarea = document.getElementById('subscription-links');
  const rawLinks = (textarea?.value || '').split('\n').filter(Boolean);

  const data = {
    sId: el.getAttribute('data-sid') || '',
    host: el.getAttribute('data-host') || '',
    subUrl: el.getAttribute('data-sub-url') || '',
    subJsonUrl: el.getAttribute('data-subjson-url') || '',
    subClashUrl: el.getAttribute('data-subclash-url') || '',
    download: el.getAttribute('data-download') || '',
    upload: el.getAttribute('data-upload') || '',
    used: el.getAttribute('data-used') || '',
    total: el.getAttribute('data-total') || '',
    remained: el.getAttribute('data-remained') || '',
    expireMs: (parseInt(el.getAttribute('data-expire') || '0', 10) || 0) * 1000,
    // Whole days for a delayed-start account (deadline stored as "N days from
    // first use"): the server reports its deadline as 0, so without this the
    // page would say "No expiry" for an account the panel shows counting down.
    expireDelayDays: parseInt(el.getAttribute('data-expire-delay') || '0', 10) || 0,
    lastOnlineMs: (parseInt(el.getAttribute('data-lastonline') || '0', 10) || 0),
    downloadByte: parseInt(el.getAttribute('data-downloadbyte') || '0', 10) || 0,
    uploadByte: parseInt(el.getAttribute('data-uploadbyte') || '0', 10) || 0,
    totalByte: parseInt(el.getAttribute('data-totalbyte') || '0', 10) || 0,
    datepicker: el.getAttribute('data-datepicker') || 'gregorian',
  };

  // Normalize lastOnline to milliseconds if it looks like seconds
  if (data.lastOnlineMs && data.lastOnlineMs < 10_000_000_000) {
    data.lastOnlineMs *= 1000;
  }

  // base64 -> UTF-8 text. atob alone returns a Latin-1 string, so a node name
  // carrying an emoji (📊, ⏳) or any non-ASCII character came back as mojibake
  // ("ð\x9F\x93\x8A") — which is exactly what the vmess/ssh tags showed while the
  // vless ones, whose names travel as a raw URI fragment, were fine.
  function b64ToUtf8(b64) {
    const normalised = String(b64 || '').replace(/-/g, '+').replace(/_/g, '/');
    const padded = normalised + '='.repeat((4 - (normalised.length % 4)) % 4);
    const bin = atob(padded);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    try {
      return new TextDecoder('utf-8', { fatal: false }).decode(bytes);
    } catch (e) {
      return bin;
    }
  }

  // Which calendar this page renders dates on. The Shamsi (Jalali) calendar is
  // the default: it is what the panel's own customer-facing screens have always
  // shown, and the subscription page exists to be read by that customer. The
  // operator can still force Gregorian through Settings -> datepicker
  // ("gregorian" / "en"), and a non-Persian panel language follows suit.
  function useJalali() {
    const d = (data.datepicker || '').toLowerCase();
    if (d === 'gregorian' || d === 'en' || d === 'english') return false;
    if (d === 'jalali' || d === 'fa' || d.indexOf('jalali') !== -1) return true;
    try {
      if (typeof LanguageManager !== 'undefined') {
        if (String(LanguageManager.getLanguage() || '').toLowerCase().startsWith('fa')) return true;
      }
    } catch (e) { /* fall through */ }
    try {
      if (typeof navigator !== 'undefined' &&
          String(navigator.language || '').toLowerCase().startsWith('fa')) return true;
    } catch (e) { /* fall through */ }
    // Default: Shamsi.
    return true;
  }

  // The panel's own calendar, in one place. A DATE, not a date-time: the two
  // fields the stat grid shows are read against "today", and the seconds that
  // followed every one of them only ever read as clutter.
  //
  // The Shamsi year is printed bare (1405/09/19). moment-jalaali's format
  // switches use a leading "j" — "jYYYY/jMM/jDD" — and the page rendered that
  // marker literally, so the customer read "j1405/j09/j19". The fields are
  // therefore composed from the library's own accessors instead of its format
  // string, which is also what keeps the Gregorian reading on the same page
  // share one shape with it.
  function formatDate(ms) {
    if (!ms || ms <= 0) return '-';
    if (typeof moment === 'undefined') {
      return (typeof IntlUtil !== 'undefined') ? IntlUtil.formatDate(ms) : new Date(ms).toLocaleString();
    }
    const m = moment(ms);
    const pad = (n) => String(n).padStart(2, '0');
    // The Jalali calendar is an EXTENSION of moment, so it may legitimately be
    // absent: a page whose script order let a later moment.min.js replace the
    // global. Asking whether the accessors exist, rather than assuming they do,
    // keeps one bad script order from throwing and blanking the whole page —
    // it degrades to the Gregorian reading instead.
    if (useJalali() && typeof m.jYear === 'function') {
      const year = m.jYear();
      if (!isNaN(year)) {
        return year + '/' + pad(m.jMonth() + 1) + '/' + pad(m.jDate());
      }
    }
    return m.year() + '/' + pad(m.month() + 1) + '/' + pad(m.date());
  }

  // One press hands the whole node list to a client, instead of a click per config.
  function copyAll() {
    copy(rawLinks.join('\n'));
  }

  function drawQR(value) {
    const canvas = document.getElementById('qrcode');
    if (!canvas) return;
    try {
      new QRious({ element: canvas, value, size: 220 });
    } catch (e) {
      console.warn(e);
    }
  }

  // The antd UMD build exposes `window.antd` (lowercase). The panel's own
  // pages also set `window.Antd` for code that was written against the older
  // PascalCase name. Mirror it here so a future caller of the page in the
  // panel context doesn't hit a missing global.
  if (typeof antd !== 'undefined' && typeof Antd === 'undefined') {
    window.Antd = antd;
  }

  // The remark of a link is, for almost every protocol, the "#fragment":
  // vless, trojan, ss, hysteria2, tuic, naive, anytls, http, socks ... all
  // carry it there. vmess (JSON payload), ssh (base64 body) and wireguard
  // (device remark) are the exceptions and are handled separately below.
  function linkFragment(link) {
    const hashIdx = link.indexOf('#');
    if (hashIdx === -1) return '';
    const frag = link.substring(hashIdx + 1).trim();
    if (!frag) return '';
    try {
      return decodeURIComponent(frag);
    } catch (e) {
      return frag;
    }
  }

  // Try to extract a human label (email/ps) from different link types
  function linkName(link, idx) {
    const raw = String(link || '');
    if (!raw) return 'Link ' + (idx + 1);
    const scheme = raw.includes('://') ? raw.split('://')[0].toLowerCase() : '';

    // vmess: the payload is base64 JSON with a "ps" (remark) field.
    if (scheme === 'vmess') {
      try {
        const json = JSON.parse(b64ToUtf8(raw.replace('vmess://', '')));
        if (json.ps) return json.ps;
        if (json.add) return json.add; // fallback host
      } catch (e) { /* not a payload we can read; try the fragment below */ }
    }

    // ssh: base64(user:pass@host:port), optionally with a "#label".
    if (scheme === 'ssh') {
      const frag = linkFragment(raw);
      if (frag) return frag;
      try {
        const decoded = b64ToUtf8(raw.substring('ssh://'.length));
        const at = decoded.lastIndexOf('@');
        if (at !== -1) return 'SSH (' + decoded.substring(at + 1) + ')';
      } catch (e) { /* ignore */ }
      return 'SSH';
    }

    // MTProto: tg://proxy?server=HOST&port=..&secret=..
    if (scheme === 'tg' || scheme === 'mtproto') {
      try {
        const qs = new URL('http://x/?' + raw.substring(raw.indexOf('?') + 1)).searchParams;
        const host = qs.get('server');
        return host ? 'MTProto (' + host + ')' : 'MTProto';
      } catch (e) { /* ignore */ }
      return 'MTProto';
    }

    // wg-c/awg: wireguard://<privkey>@host:port?..#remark -> the remark names
    // the device; fall back to the endpoint so a link without one still reads.
    if (scheme === 'wireguard') {
      const frag = linkFragment(raw);
      if (frag) return frag;
      const at = raw.indexOf('@');
      const qIdx = raw.indexOf('?');
      return at !== -1 ? 'WireGuard (' + raw.substring(at + 1, qIdx === -1 ? undefined : qIdx) + ')'
                       : 'WireGuard';
    }

    // Every other protocol: the "#fragment" is the remark.
    const frag = linkFragment(raw);
    if (frag) return frag;

    // No fragment: look for a remark/email query parameter.
    try {
      const qIdx = raw.indexOf('?');
      if (qIdx !== -1) {
        const qs = new URL('http://x/?' + raw.substring(qIdx + 1)).searchParams;
        if (qs.get('remark')) return qs.get('remark');
        if (qs.get('email')) return qs.get('email');
        if (qs.get('name')) return qs.get('name');
      }
    } catch (e) { /* ignore */ }

    // Last resort: the host between "://" and "@".
    const at = raw.indexOf('@');
    const protSep = raw.indexOf('://');
    if (at !== -1 && protSep !== -1) return raw.substring(protSep + 3, at);

    return 'Link ' + (idx + 1);
  }

  // A 3-4 character protocol badge for the link rows. vless -> "VLESS",
  // ssh -> "SSH", wireguard -> "WG", etc. Anything unrecognised falls back to
  // the uppercase first chunk of the scheme so a new protocol still reads.
  function protocolBadge(link) {
    if (typeof link !== 'string' || !link.includes('://')) return '?';
    const scheme = link.split('://', 1)[0];
    const map = {
      vless: 'VLESS',
      trojan: 'TROJAN',
      vmess: 'VMESS',
      ss: 'SS',
      shadowsocks: 'SS',
      hysteria: 'H2',
      hy2: 'H2',
      tuic: 'TUIC',
      naive: 'NP',
      anytls: 'ATLS',
      wireguard: 'WG',
      ssh: 'SSH',
      tg: 'MT',
      dokodemo: 'DK',
      openvpn: 'OVPN',
      openconnect: 'OC',
      l2tp: 'L2TP',
      pptp: 'PPTP',
      sstp: 'SSTP',
      ikev2: 'IKEv2',
      gre: 'GRE',
      mtproto: 'MT',
      socks: 'SOCKS',
      http: 'HTTP',
    };
    return map[scheme] || scheme.slice(0, 4).toUpperCase();
  }

  function open(url) {
    window.location.href = url;
  }

  function copy(text) {
    ClipboardManager.copyText(text).then(ok => {
      const messageType = ok ? 'success' : 'error';
      Vue.prototype.$message[messageType](ok ? 'Copied' : 'Copy failed');
    });
  }

  // Native Web Share API when available; on phones that means a real share
  // sheet (iMessage, Telegram, WhatsApp...), on desktops a copy-to-clipboard
  // fallback so the button never does nothing.
  async function share() {
    const text = [
      this.app.subUrl,
      this.app.subJsonUrl,
      this.app.subClashUrl,
    ].filter(Boolean).join('\n');
    if (navigator.share) {
      try {
        await navigator.share({ title: this.app.sId, text: 'UniQue subscription: ' + text });
        return;
      } catch (e) { /* user cancelled or API not actually supported */ }
    }
    copy(text);
  }

  const app = new Vue({
    delimiters: ['[[', ']]'],
    el: '#app',
    data: {
      themeSwitcher,
      app: data,
      links: rawLinks,
      host: data.host || '',
      lang: '',
      // Active tab of the Sanaei-style tab bar (resolved in mounted).
      subTab: '',
      hasConfigFiles: false,
      viewportWidth: (typeof window !== 'undefined' ? window.innerWidth : 1024),
      // The page is always "as of now"; a static timestamp is enough for the
      // footer and it makes the page honest ("you are seeing data as of X").
      // Rendered on the same calendar as the rest of the page.
      refreshedAt: formatDate(Date.now()),
    },
    async mounted() {
      this.lang = LanguageManager.getLanguage();
      const tpl = document.getElementById('subscription-data');
      const sj = tpl ? tpl.getAttribute('data-subjson-url') : '';
      const sc = tpl ? tpl.getAttribute('data-subclash-url') : '';
      if (sj) this.app.subJsonUrl = sj;
      if (sc) this.app.subClashUrl = sc;
      this.hasConfigFiles = !!(tpl && tpl.getAttribute('data-has-configs') === '1');
      this.subTab = this.hasLinksTab ? 'links'
        : (this.hasConfigsTab ? 'configs' : (this.hasAppsTab ? 'apps' : 'links'));
      drawQR(this.app.subUrl);
      try {
        const elJson = document.getElementById('qrcode-subjson');
        if (elJson && this.app.subJsonUrl) {
          new QRious({ element: elJson, value: this.app.subJsonUrl, size: 220 });
        }
        const elClash = document.getElementById('qrcode-subclash');
        if (elClash && this.app.subClashUrl) {
          new QRious({ element: elClash, value: this.app.subClashUrl, size: 220 });
        }
      } catch (e) { /* ignore */ }
      this._onResize = () => { this.viewportWidth = window.innerWidth; };
      window.addEventListener('resize', this._onResize);
    },
    beforeDestroy() {
      if (this._onResize) window.removeEventListener('resize', this._onResize);
    },
    computed: {
      // Persian/Arabic panel language -> right-to-left layout. The rest of the
      // page is LTR; only the shell flips. The host string stays LTR inside an
      // rtl document so it doesn't get mirrored.
      rtl() {
        return /^(fa|ar)/.test(String(this.lang || '').toLowerCase());
      },
      // ------------------------------------------------------------------
      // App-install cards: the 3X-UI-style grid — one card per app, each with
      // its real deep link, split by platform (Android/iOS) detected from the
      // visitor's user agent. The old page had two dropdowns; the grid is what
      // an end customer actually taps.
      // ------------------------------------------------------------------
      appGrid() {
        const encSub = encodeURIComponent(this.app.subUrl);
        const name = encodeURIComponent(this.app.sId || 'Subscription');
        const profile = encodeURIComponent(this.app.sId || 'Subscription');
        const all = {
          V2Box: { android: `v2box://install-sub?url=${encSub}&name=${name}`, ios: `v2box://install-sub?url=${encSub}&name=${name}` },
          'V2RayNG': { android: `v2rayng://install-config?url=${encSub}`, ios: null },
          'Sing-box': { android: `sing-box://import-remote-profile?url=${encSub}#${profile}`, ios: `sing-box://import-remote-profile?url=${encSub}#${profile}` },
          V2RayTun: { android: `v2raytun://import/${this.app.subUrl}`, ios: `v2raytun://import/${this.app.subUrl}` },
          Happ: { android: `happ://add/${this.app.subUrl}`, ios: `happ://add/${this.app.subUrl}` },
          Incy: { android: `incy://add/${this.app.subUrl}`, ios: `incy://add/${this.app.subUrl}` },
          Shadowrocket: { android: null, ios: this.shadowrocketUrl },
          Streisand: { android: null, ios: this.streisandUrl },
        };
        const plat = this.isIOS ? 'ios' : 'android';
        // Every app with a link for THIS platform; the deep link opens the
        // app's install/import screen directly, no copy needed.
        const out = [];
        for (const [k, v] of Object.entries(all)) {
          if (v[plat]) out.push({ name: k, url: v[plat] });
        }
        return out;
      },
      isIOS() {
        return /iphone|ipad|ipod|macintosh/i.test(navigator.userAgent);
      },
      isMobile() {
        return this.viewportWidth < 576;
      },
      isUnlimited() {
        return !this.app.totalByte;
      },
      isActive() {
        const now = Date.now();
        const expiryOk = !this.app.expireMs || this.app.expireMs >= now;
        const trafficOk = !this.app.totalByte || (this.app.uploadByte + this.app.downloadByte) <= this.app.totalByte;
        return expiryOk && trafficOk;
      },
      // Usage percentage (0-100) for the ring + progress bar. Capped accounts
      // report totalByte; unlimited ones show no ring at all.
      usagePct() {
        if (!this.app.totalByte) return 0;
        const used = this.app.uploadByte + this.app.downloadByte;
        return Math.min(100, Math.round((used / this.app.totalByte) * 100));
      },
      // QR section is hidden when all three formats are already visible as
      // cards: the cards are the primary interface, the QR is secondary.
      showQr() {
        return this.app.subUrl || this.app.subJsonUrl || this.app.subClashUrl;
      },
      // Tab visibility mirrors the sections below: Links (QR + config files),
      // Configs (individual links), Apps (install grid). The tab bar itself
      // only renders when more than one tab exists.
      hasLinksTab() {
        return !!(this.app.subUrl || this.app.subJsonUrl || this.app.subClashUrl || this.hasConfigFiles);
      },
      hasConfigsTab() {
        return this.links.length > 0;
      },
      hasAppsTab() {
        return this.appGrid.length > 0;
      },
      visibleTabCount() {
        return (this.hasLinksTab ? 1 : 0) + (this.hasConfigsTab ? 1 : 0) + (this.hasAppsTab ? 1 : 0);
      },
      shadowrocketUrl() {
        const rawUrl = this.app.subUrl + '?flag=shadowrocket';
        const base64Url = btoa(rawUrl);
        const remark = encodeURIComponent(this.app.sId || 'Subscription');
        return `shadowrocket://add/sub/${base64Url}?remark=${remark}`;
      },
      v2boxUrl() {
        return `v2box://install-sub?url=${encodeURIComponent(this.app.subUrl)}&name=${encodeURIComponent(this.app.sId)}`;
      },
      streisandUrl() {
        return `streisand://import/${encodeURIComponent(this.app.subUrl)}`;
      },
      v2raytunUrl() {
        return this.app.subUrl;
      },
      npvtunUrl() {
        return this.app.subUrl;
      },
      happUrl() {
        return `happ://add/${this.app.subUrl}`;
      }
    },
    methods: {
      setSubTab(tab) { this.subTab = tab; },
      copy,
      copyAll,
      // Copy all three subscription URLs (sub, JSON, Clash) as one block.
      copySubAll() {
        const parts = [this.app.subUrl, this.app.subJsonUrl, this.app.subClashUrl].filter(Boolean);
        if (parts.length) copy(parts.join('\n'));
      },
      open,
      linkName,
      protocolBadge,
      formatDate,
      share,
      openApp(url) {
        // A deep link the OS cannot handle (app not installed) must not crash
        // the page: open it in a new tab, where the store or the app handles it.
        window.open(url, '_blank');
      },
      // One antd icon per app, so the grid card reads as an app icon without
      // shipping a sprite sheet. The icons are generic-but-recognizable
      // (android/apple/globe/...); a future phase can swap in real logos.
      appIcon(name) {
        switch (name) {
          case 'V2Box': return 'appstore';
          case 'V2RayNG': return 'android';
          case 'Sing-box': return 'global';
          case 'V2RayTun': return 'mobile';
          case 'Happ': return 'mobile';
          case 'Incy': return 'mobile';
          case 'Shadowrocket': return 'apple';
          case 'Streisand': return 'apple';
          default: return 'link';
        }
      },
      i18nLabel(key) {
        return '{{ i18n "' + key + '" }}';
      },
    },
  });
})();
