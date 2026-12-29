// Deterministic fake upstream for the T4.5 channels-test parity group.
// Both the Node API and the Go API hit this same server, one after the other,
// so every response body below must be a pure function of the request path.
const http = require('node:http');

const PORT = Number(process.env.NP_UPSTREAM_PORT || 3279);

function body(res, status, payload) {
  const text = typeof payload === 'string' ? payload : JSON.stringify(payload);
  res.writeHead(status, { 'content-type': 'application/json; charset=utf-8' });
  res.end(text);
}

const server = http.createServer((req, res) => {
  const url = new URL(req.url, `http://127.0.0.1:${PORT}`);
  const chunks = [];
  req.on('data', (c) => chunks.push(c));
  req.on('end', () => {
    // Path-specific deterministic replies.
    if (url.pathname === '/hook') return body(res, 200, 'ok-from-fixture');
    if (url.pathname === '/hook-fail') return body(res, 500, 'fixture says nope');
    if (url.pathname === '/push') return body(res, 200, { code: 200, message: 'bark-ok' });
    if (url.pathname === '/send_msg') return body(res, 200, { retcode: 0, status: 'onebot-ok' });
    if (url.pathname === '/webhook') return body(res, 200, 'discord-ok');
    return body(res, 404, 'no-such-fixture-route');
  });
});

server.listen(PORT, '127.0.0.1', () => {
  console.log(`[upstream] listening on http://127.0.0.1:${PORT}`);
});

process.on('SIGTERM', () => server.close(() => process.exit(0)));
process.on('SIGINT', () => server.close(() => process.exit(0)));