// 调试示例：Go 单个 HTTP 服务，/actuator/health 返回当前版本。
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
)

func main() {
	port := os.Getenv("APP_PORT")
	if port == "" {
		port = "18104"
	}
	version := os.Getenv("APP_VERSION")
	if version == "" {
		version = "1.0.0"
	}
	body := fmt.Sprintf("{\"status\":\"UP\",\"app\":\"go-demo\",\"version\":%q}\n", version)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if r.URL.Path != "/actuator/health" && r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	})
	addr := "127.0.0.1:" + port
	log.Printf("go-demo listening on %s version=%s", addr, version)
	log.Fatal(http.ListenAndServe(addr, handler))
}
