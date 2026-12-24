import com.sun.net.httpserver.HttpExchange;
import com.sun.net.httpserver.HttpServer;

import java.io.IOException;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

/** 调试示例：极简 Java HTTP 服务，/actuator/health 返回当前版本。 */
public class App {
    public static void main(String[] args) throws Exception {
        int port = Integer.parseInt(System.getenv().getOrDefault("APP_PORT", "18101"));
        String version = System.getenv().getOrDefault("APP_VERSION", "1.0.0");
        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", port), 0);
        server.createContext("/actuator/health", exchange -> respond(exchange, version));
        server.createContext("/", exchange -> respond(exchange, version));
        server.start();
        System.out.println("java-demo listening on 127.0.0.1:" + port + " version=" + version);
    }

    private static void respond(HttpExchange exchange, String version) throws IOException {
        byte[] body = ("{\"status\":\"UP\",\"app\":\"java-demo\",\"version\":\"" + version + "\"}\n")
                .getBytes(StandardCharsets.UTF_8);
        exchange.getResponseHeaders().set("Content-Type", "application/json; charset=utf-8");
        exchange.sendResponseHeaders(200, body.length);
        try (OutputStream out = exchange.getResponseBody()) {
            out.write(body);
        }
    }
}
