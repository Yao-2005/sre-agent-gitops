package main

import (
    "bytes"
    "context"
    "encoding/json"
    "fmt"
    "io"
    "log"
    "net/http"
    "os"
    "strings"
    "time"

    corev1 "k8s.io/api/core/v1"
    metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
    "k8s.io/client-go/kubernetes"
    "k8s.io/client-go/rest"
)

type Config struct {
    PrometheusURL string
    OllamaURL     string
    OllamaModel   string
    Namespaces    []string
    CheckInterval time.Duration
}

type OllamaRequest struct {
    Model  string `json:"model"`
    Prompt string `json:"prompt"`
    Stream bool   `json:"stream"`
}

type OllamaResponse struct {
    Response string `json:"response"`
}

type ActionSuggestion struct {
    Action string `json:"action"` // restart_pod, ignore, etc.
    Reason string `json:"reason"`
}

var (
    config Config
    clientset *kubernetes.Clientset
)

func init() {
    promURL := os.Getenv("PROMETHEUS_URL")
    if promURL == "" {
        promURL = "http://prometheus-stack-kube-prom-prometheus.monitoring:9090"
    }
    ollamaURL := os.Getenv("OLLAMA_URL")
    if ollamaURL == "" {
        ollamaURL = "http://ollama.ai-services:11434"
    }
    model := os.Getenv("OLLAMA_MODEL")
    if model == "" {
        model = "qwen:0.5b"
    }
    namespacesStr := os.Getenv("NAMESPACES_TO_WATCH")
    if namespacesStr == "" {
        namespacesStr = "test-apps"
    }
    intervalStr := os.Getenv("CHECK_INTERVAL")
    interval := 30 * time.Second
    if intervalStr != "" {
        if d, err := time.ParseDuration(intervalStr); err == nil {
            interval = d
        }
    }

    config = Config{
        PrometheusURL: promURL,
        OllamaURL:     ollamaURL,
        OllamaModel:   model,
        Namespaces:    strings.Split(namespacesStr, ","),
        CheckInterval: interval,
    }

    // 创建 Kubernetes clientset
    k8sConfig, err := rest.InClusterConfig()
    if err != nil {
        log.Fatalf("无法加载集群内配置: %v", err)
    }
    clientset, err = kubernetes.NewForConfig(k8sConfig)
    if err != nil {
        log.Fatalf("无法创建 Kubernetes client: %v", err)
    }
}

func main() {
    log.Println("SRE Agent 启动，配置:", config)
    for {
        checkAndRepair()
        time.Sleep(config.CheckInterval)
    }
}

func checkAndRepair() {
    for _, ns := range config.Namespaces {
        log.Printf("检查命名空间 %s", ns)

        // 1. 通过 Prometheus 发现故障 Pod
        unhealthyPods, err := getUnhealthyPodsFromPrometheus(ns)
        if err != nil {
            log.Printf("查询 Prometheus 失败: %v", err)
            continue
        }

        if len(unhealthyPods) == 0 {
            log.Printf("命名空间 %s 无故障 Pod", ns)
            continue
        }

        for _, podName := range unhealthyPods {
            log.Printf("发现故障 Pod: %s/%s", ns, podName)

            // 2. 收集事件和日志
            events := getPodEvents(ns, podName)
            logs := getPodLogs(ns, podName)

            // 3. 构造 Prompt 发送给 Ollama
            prompt := fmt.Sprintf(`你是一个 Kubernetes SRE 专家。以下是一个故障 Pod 的信息：
命名空间: %s
Pod 名称: %s
最近事件: %s
最后日志: %s
请分析原因，并以 JSON 格式返回建议的操作。可能的操作有：restart_pod（重启 Pod）、ignore（忽略）、其他你认为合适的动作。
输出格式: {"action": "操作", "reason": "简短原因"}`, ns, podName, events, logs)

            suggestion := callOllama(prompt)
            log.Printf("Ollama 建议: %+v", suggestion)

            // 4. 执行建议
            if suggestion.Action == "restart_pod" {
                log.Printf("执行重启 Pod: %s/%s", ns, podName)
                err := deletePod(ns, podName)
                if err != nil {
                    log.Printf("删除 Pod 失败: %v", err)
                }
            } else {
                log.Printf("忽略 Pod %s，原因: %s", podName, suggestion.Reason)
            }
        }
    }
}

func getUnhealthyPodsFromPrometheus(namespace string) ([]string, error) {
    // 使用 PromQL 查询非 Running 状态的 Pod
    query := fmt.Sprintf(`kube_pod_status_phase{namespace="%s", phase!="Running"}`, namespace)
    resp, err := http.Get(fmt.Sprintf("%s/api/v1/query?query=%s", config.PrometheusURL, query))
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()

    body, _ := io.ReadAll(resp.Body)
    var result map[string]interface{}
    if err := json.Unmarshal(body, &result); err != nil {
        return nil, err
    }

    var pods []string
    if data, ok := result["data"].(map[string]interface{}); ok {
        if results, ok := data["result"].([]interface{}); ok {
            for _, item := range results {
                if m, ok := item.(map[string]interface{}); ok {
                    if metric, ok := m["metric"].(map[string]interface{}); ok {
                        if pod, ok := metric["pod"].(string); ok {
                            pods = append(pods, pod)
                        }
                    }
                }
            }
        }
    }
    return pods, nil
}

func getPodEvents(namespace, podName string) string {
    events, err := clientset.CoreV1().Events(namespace).List(context.TODO(), metav1.ListOptions{
        FieldSelector: fmt.Sprintf("involvedObject.name=%s", podName),
    })
    if err != nil {
        return fmt.Sprintf("获取事件失败: %v", err)
    }
    var lines []string
    for i, e := range events.Items {
        if i >= 5 { // 只取最近5条
            break
        }
        lines = append(lines, fmt.Sprintf("%s: %s", e.Reason, e.Message))
    }
    return strings.Join(lines, "\n")
}

func getPodLogs(namespace, podName string) string {
    logOptions := &corev1.PodLogOptions{
        TailLines: int64Ptr(20),
    }
    req := clientset.CoreV1().Pods(namespace).GetLogs(podName, logOptions)
    logs, err := req.Stream(context.TODO())
    if err != nil {
        return fmt.Sprintf("获取日志失败: %v", err)
    }
    defer logs.Close()

    buf := new(strings.Builder)
    _, err = io.Copy(buf, logs)
    if err != nil {
        return fmt.Sprintf("读取日志失败: %v", err)
    }
    return buf.String()
}

func int64Ptr(i int64) *int64 { return &i }

func callOllama(prompt string) ActionSuggestion {
    reqBody := OllamaRequest{
        Model:  config.OllamaModel,
        Prompt: prompt,
        Stream: false,
    }
    jsonData, _ := json.Marshal(reqBody)
    resp, err := http.Post(config.OllamaURL+"/api/generate", "application/json", bytes.NewReader(jsonData))
    if err != nil {
        log.Printf("调用 Ollama 失败: %v", err)
        return ActionSuggestion{Action: "unknown", Reason: "Ollama 调用失败"}
    }
    defer resp.Body.Close()

    body, _ := io.ReadAll(resp.Body)
    var ollamaResp OllamaResponse
    if err := json.Unmarshal(body, &ollamaResp); err != nil {
        log.Printf("解析 Ollama 响应失败: %v", err)
        return ActionSuggestion{Action: "unknown", Reason: "响应解析失败"}
    }

    // 尝试从响应中提取 JSON
    var suggestion ActionSuggestion
    // 简单提取第一个 { ... } 块
    start := strings.Index(ollamaResp.Response, "{")
    end := strings.LastIndex(ollamaResp.Response, "}")
    if start != -1 && end != -1 && end > start {
        jsonStr := ollamaResp.Response[start:end+1]
        if err := json.Unmarshal([]byte(jsonStr), &suggestion); err != nil {
            log.Printf("提取的 JSON 解析失败: %v", err)
            suggestion = ActionSuggestion{Action: "unknown", Reason: ollamaResp.Response}
        }
    } else {
        suggestion = ActionSuggestion{Action: "unknown", Reason: ollamaResp.Response}
    }
    return suggestion
}

func deletePod(namespace, podName string) error {
    return clientset.CoreV1().Pods(namespace).Delete(context.TODO(), podName, metav1.DeleteOptions{})
}
