import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;

import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

/**
 * 模拟一个可部署的 jar：用 JDK 自带的 HttpServer 起一个 HTTP 服务。
 *
 * 环境变量：
 *   APP_PORT           监听端口，默认 18091
 *   APP_VERSION        版本号，原样回显
 *   APP_HEALTH_STATUS  /actuator/health 的状态码，默认 200；设为 503 可模拟坏版本
 */
public class MockApp {

    public static void main(String[] args) throws IOException {
        int port = Integer.parseInt(env("APP_PORT", "18091"));
        String version = env("APP_VERSION", "dev");
        int healthStatus = Integer.parseInt(env("APP_HEALTH_STATUS", "200"));

        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", port), 0);
        server.createContext("/actuator/health", exchange ->
                respond(exchange, healthStatus, "{\"status\":\"" + (healthStatus < 400 ? "UP" : "DOWN") + "\"}"));
        server.createContext("/", exchange -> respond(exchange, 200,
                "{\"app\":\"mock-app\",\"version\":\"" + version + "\",\"pid\":" + ProcessHandle.current().pid() + "}"));
        server.start();
        System.out.println("mock-app " + version + " listening on 127.0.0.1:" + port);
    }

    private static void respond(HttpExchange exchange, int status, String body) throws IOException {
        byte[] bytes = body.getBytes(StandardCharsets.UTF_8);
        exchange.getResponseHeaders().add("Content-Type", "application/json");
        exchange.sendResponseHeaders(status, bytes.length);
        try (OutputStream out = exchange.getResponseBody()) {
            out.write(bytes);
        }
    }

    private static String env(String key, String def) {
        String v = System.getenv(key);
        return v == null || v.isEmpty() ? def : v;
    }
}
