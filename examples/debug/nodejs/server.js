// 调试示例：零依赖 Node.js HTTP 服务，/actuator/health 返回当前版本。
const http = require("node:http");

const port = Number(process.env.APP_PORT || 18102);
const version = process.env.APP_VERSION || "1.0.0";

const server = http.createServer((req, res) => {
  if (req.url === "/actuator/health" || req.url === "/") {
    const body = JSON.stringify({ status: "UP", app: "node-demo", version }) + "\n";
    res.writeHead(200, { "Content-Type": "application/json; charset=utf-8" });
    res.end(body);
    return;
  }
  res.writeHead(404, { "Content-Type": "text/plain; charset=utf-8" });
  res.end("not found\n");
});

server.listen(port, "127.0.0.1", () => {
  console.log(`node-demo listening on 127.0.0.1:${port} version=${version}`);
});
