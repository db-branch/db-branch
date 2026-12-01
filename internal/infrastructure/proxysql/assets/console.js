// The ProxySQL page of the console: every node's proxy at a glance. The text
// of statements comes from clients, so the page builds elements and sets
// textContent; it never writes HTML.
(function () {
  "use strict";

  var lang = new URLSearchParams(location.search).get("lang") === "ja" ? "ja" : "en";
  var ja = {
    "ProxySQL": "ProxySQL",
    "Nodes up": "稼働ノード",
    "Queries / s": "クエリ / 秒",
    "Client connections": "クライアント接続",
    "Slow queries": "遅いクエリ",
    "Servers not online": "オンラインでないサーバー",
    "Nodes": "ノード",
    "Node": "ノード",
    "State": "状態",
    "Total queries": "累計クエリ",
    "up": "稼働",
    "down": "停止",
    "Branches": "ブランチ",
    "Branch": "ブランチ",
    "Servers": "サーバー数",
    "Status": "状態",
    "In use": "使用中",
    "Idle": "空き",
    "Connect errors": "接続エラー",
    "Queries": "クエリ",
    "Comment rule hits": "コメント規則の一致",
    "Top statements": "負荷の大きい文",
    "User": "ユーザー",
    "Statement": "文",
    "Count": "回数",
    "Total (ms)": "合計 (ms)",
    "Average (ms)": "平均 (ms)",
    "Deleted": "削除済み",
    "Nothing yet.": "まだありません。",
    "Could not read: ": "取得できません: ",
    "Updated ": "更新 ",
    "Statistics that could not be read: ": "読めなかった統計: ",
    "No node answered.": "応答したノードがありません。"
  };
  function t(s) { return (lang === "ja" && ja[s]) || s; }

  var nf = new Intl.NumberFormat(lang);
  function num(n) { return nf.format(Math.round(n)); }
  function ms(us) { return (us / 1000).toLocaleString(lang, { maximumFractionDigits: 1 }); }
  function rate(n) { return n.toLocaleString(lang, { maximumFractionDigits: 1 }); }

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  }

  function tile(label, value, bad) {
    var d = el("div", "tile" + (bad ? " bad" : ""));
    d.appendChild(el("div", "tile-value", value));
    d.appendChild(el("div", "tile-label", label));
    return d;
  }

  // cells are strings, or {text, cls, title} for styling.
  function table(head, rows) {
    var wrap = el("div", "table-wrap");
    if (rows.length === 0) {
      wrap.appendChild(el("p", "muted", t("Nothing yet.")));
      return wrap;
    }
    var tb = el("table");
    var tr = el("tr");
    head.forEach(function (h) { tr.appendChild(el("th", "", t(h))); });
    tb.appendChild(el("thead")).appendChild(tr);
    var body = el("tbody");
    rows.forEach(function (r) {
      var row = el("tr");
      r.forEach(function (c) {
        var cell = typeof c === "object" ? c : { text: c };
        var td = el("td", cell.cls || "", cell.text);
        if (cell.title) td.title = cell.title;
        row.appendChild(td);
      });
      body.appendChild(row);
    });
    tb.appendChild(body);
    wrap.appendChild(tb);
    return wrap;
  }

  function section(title, content) {
    var s = el("section");
    s.appendChild(el("h2", "", t(title)));
    s.appendChild(content);
    return s;
  }

  function status(s, deleted) {
    return { text: s, cls: deleted ? "muted" : s === "ONLINE" ? "ok" : "bad" };
  }

  // A branch that is gone keeps its number: ProxySQL still lists its server.
  function branchName(name, deleted, hostgroup) {
    if (name) return name;
    return (deleted ? t("Deleted") + " (hostgroup " : "hostgroup ") + hostgroup + (deleted ? ")" : "");
  }

  function render(rep, problems) {
    var app = document.getElementById("app");
    var tot = rep.totals;
    var frag = document.createDocumentFragment();

    var head = el("header", "head");
    head.appendChild(el("h1", "", t("ProxySQL")));
    head.appendChild(el("span", "muted", t("Updated ") + new Date(rep.time).toLocaleTimeString(lang)));
    frag.appendChild(head);

    if (problems.length) frag.appendChild(el("p", "warn", problems.join(" ")));

    var tiles = el("div", "tiles");
    tiles.appendChild(tile(t("Nodes up"), tot.nodes_up + " / " + (tot.nodes_up + tot.nodes_down), tot.nodes_down > 0));
    tiles.appendChild(tile(t("Queries / s"), rate(tot.qps)));
    tiles.appendChild(tile(t("Client connections"), num(tot.client_connections)));
    tiles.appendChild(tile(t("Slow queries"), num(tot.slow_queries)));
    tiles.appendChild(tile(t("Servers not online"), num(tot.backends_down), tot.backends_down > 0));
    frag.appendChild(tiles);

    frag.appendChild(section("Nodes", table(
      ["Node", "State", "Queries / s", "Client connections", "Total queries"],
      rep.nodes.map(function (n) {
        if (!n.stats) return [n.node, { text: t("down"), cls: "bad", title: n.error }, "", "", { text: n.error, cls: "muted" }];
        return [n.node, { text: t("up"), cls: "ok" }, rate(n.qps), num(n.stats.client_connections), num(n.stats.questions)];
      }))));

    frag.appendChild(section("Branches", table(
      ["Branch", "Servers", "Status", "In use", "Idle", "Connect errors", "Queries", "Comment rule hits"],
      rep.branches.map(function (b) {
        return [b.deleted ? branchName("", true, b.hostgroup) : b.branch, num(b.backends), status(b.status, b.deleted), num(b.conn_used), num(b.conn_free), num(b.conn_err), num(b.queries), num(b.rule_hits)];
      }))));

    frag.appendChild(section("Top statements", table(
      ["Branch", "User", "Statement", "Count", "Total (ms)", "Average (ms)"],
      rep.digests.map(function (d) {
        return [branchName(d.branch, d.deleted, d.hostgroup), d.user, { text: d.text, cls: "mono wrap" }, num(d.count), ms(d.total_us), ms(d.count ? d.total_us / d.count : 0)];
      }))));

    app.replaceChildren(frag);
  }

  function showError(message) {
    var app = document.getElementById("app");
    var old = app.querySelector(".fetch-error");
    if (old) old.remove();
    var p = el("p", "warn fetch-error", t("Could not read: ") + message);
    app.insertBefore(p, app.firstChild);
  }

  function getJSON(url) {
    return fetch(url, { credentials: "same-origin", headers: { Accept: "application/json" } }).then(function (r) {
      return r.json().catch(function () { return {}; }).then(function (body) {
        if (!r.ok) throw new Error((body.error && body.error.message) || r.status + " " + r.statusText);
        return body;
      });
    });
  }

  function refresh() {
    return getJSON("/v1/cluster")
      .then(function (c) {
        var names = (c.nodes || []).map(function (n) { return n.name; });
        return getJSON("/v1/ext/proxysql/cluster" + (names.length ? "?nodes=" + encodeURIComponent(names.join(",")) : ""));
      })
      .then(function (rep) {
        var problems = [];
        rep.nodes.forEach(function (n) {
          ((n.stats && n.stats.problems) || []).forEach(function (p) { problems.push(n.node + ": " + p); });
        });
        render(rep, problems.length ? [t("Statistics that could not be read: ") + problems.join("; ")] : []);
      })
      .catch(function (e) { showError(e.message); });
  }

  // One polling chain at a time: leaving the tab ends the chain (the answer
  // in flight is still drawn), coming back starts a new one.
  var timer = null;
  var chain = 0;
  function loop() {
    var mine = ++chain;
    refresh().then(function () {
      if (mine === chain && !document.hidden) timer = setTimeout(loop, 5000);
    });
  }
  document.addEventListener("visibilitychange", function () {
    clearTimeout(timer);
    if (document.hidden) chain++;
    else loop();
  });
  loop();
})();
