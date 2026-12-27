const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { test } = require('node:test');

const html = fs.readFileSync(path.join(__dirname, 'html/index.html'), 'utf8');
const inputs = {
  fDay: { value: '20261227' }, fHour: { value: '01' }, fHourEnd: { value: '02' }, fHourMode: { value: 'range' },
  fDispatchGranularity: { value: '7' }, fApp: { value: 'nuoyun, a.b' }, fAppOp: { value: 'in' },
  catalog: { value: 'hive_miku' }, schema: { value: 'miku' }, table: { value: 'dwd_flowd_miku_streamd_log' },
};
const context = vm.createContext({ $: (id) => inputs[id] });
const between = (start, end) => html.slice(html.indexOf(start), html.indexOf(end, html.indexOf(start)));
vm.runInContext([
  between('  function sqlStr(', '  // remoteaddr'),
  between('  function splitCommaList(', '  // 宽表'),
  between('  function nsFromMs(', '  /*'),
  between('  function dispatchRateOn(', '  function idleTableRef('),
].join('\n'), context);
const columns = ['nodeid', 'time', 'remote-isp', 'remote-region', 'count', 'lag_duration', 'cost_time'];
const entries = (rows) => rows.map((row) => ({ columns, row }));
const time = '2026-12-27 01:59';

test('inline page scripts parse', () => {
  for (const [, script] of html.matchAll(/<script\b[^>]*>([\s\S]*?)<\/script>/gi)) new vm.Script(script);
});

test('node and user metrics join independently and overall uses a weighted ratio', () => {
  const nodes = entries([['node-a', time, '', '', 100], ['node-b', time, '', '', 300]]);
  const users = entries([['', time, '移动', '江苏', 250], ['', time, '电信', '浙江', 150]]);
  const connected = entries([
    ['node-a', time, '移动', '江苏', 50, 1, 100],
    ['node-b', time, '移动', '江苏', 150, 2, 200],
    ['node-b', time, '电信', '浙江', 90, 3, 300],
  ]);
  const report = context.buildDispatchReport(nodes, users, connected, 7, []);
  assert.equal(report.byNode.find((r) => r.nodeid === 'node-b').rate, 80);
  assert.equal(report.byRegionISP.find((r) => r.region === '江苏').rate, 80);
  assert.equal(report.byRegionISP.find((r) => r.region === '浙江').rate, 60);
  assert.equal(report.overall[0].dispatch, 400);
  assert.equal(report.overall[0].connected, 290);
  assert.equal(report.overall[0].rate, 72.5);
  assert.equal(report.byNode.find((r) => r.nodeid === 'node-b').lagRate, 1);
});

test('zero denominators stay null and counts above dispatch remain visible', () => {
  const report = context.buildDispatchReport(entries([['a', time, '', '', 10]]), [],
    entries([['a', time, '', '', 12], ['b', time, '', '', 3]]), 5, []);
  assert.equal(report.byNode.find((r) => r.nodeid === 'a').rate, 120);
  assert.equal(report.byNode.find((r) => r.nodeid === 'b').rate, null);
  assert.equal(context.buildDispatchReport([], [], [], 5, []).overall.length, 0);
});

test('SQL deduplicates across hours and uses matching day-anchored windows and bucket filters', () => {
  const sql = context.dispatchSQL(['01', '02'], 7);
  assert.match(sql, /COUNT\(DISTINCT requestid\)/);
  assert.match(sql, /hour IN \('01', '02'\)/);
  assert.match(sql, /httpresponsecode NOT IN \(302, 307\)/);
  assert.match(sql, /appname IN \('nuoyun', 'a.b'\)/);
  const midnight = Date.parse('2026-12-27T00:00:00+08:00') / 1000;
  assert.ok(sql.includes('(ts / 1000000000 - ' + midnight + ') / 420 * 420 + ' + midnight));
  assert.ok(sql.includes('ts >= ' + String(BigInt(midnight + 3600) * 1000000000n)));
  assert.ok(sql.includes('ts < ' + String(BigInt(midnight + 10800) * 1000000000n)));
});
