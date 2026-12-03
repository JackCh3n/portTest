package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const maxBenchLatencySamples = 1_000_000

type benchWorkerStats struct {
	success       int64
	failed        int64
	networkErrors int64
	bodyErrors    int64
	non2xx        int64
	bytesIn       int64
	bytesOut      int64
	statusCounts  map[int]int64
}

// runBenchMode 轻量 HTTP 压测模式
// 用法:
//
//	port-test -bench https://example.com                 100 请求, 10 并发
//	port-test -bench https://example.com -n 1000 -c 50   1000 请求, 50 并发
//	port-test -bench http://api.com/login -X POST -d 'a=1'   POST 压测
//	port-test -bench https://x.com -k -timeout 10        忽略证书 + 超时
//	port-test -bench https://x.com -L                    跟随重定向
//	port-test -bench https://x.com -ka                   复用连接 (keep-alive)
func runBenchMode(posArgs []string, method, data string, headers headerList, insecure, followRedirect, keepAlive bool, timeoutSec, total, concurrency int) {
	// 校验 URL
	if len(posArgs) == 0 {
		fmt.Println("  错误: 请指定压测 URL")
		fmt.Println("  用法: port-test -bench <url> [-n <请求数>] [-c <并发>] [-X <method>] [-d <data>]")
		os.Exit(exitUsage)
	}
	url := posArgs[0]
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		fmt.Printf("  错误: 无效 URL (需以 http:// 或 https:// 开头): %s\n", url)
		os.Exit(exitUsage)
	}

	// 参数校验
	if total <= 0 {
		fmt.Println("  警告: 无效请求数, 使用默认 100")
		total = 100
	}
	if concurrency <= 0 {
		fmt.Println("  警告: 无效并发数, 使用默认 10")
		concurrency = 10
	}
	if concurrency > total {
		fmt.Printf("  提示: 并发数 %d 超过请求数, 调整为 %d\n", concurrency, total)
		concurrency = total
	}

	// 默认方法 GET，指定 -d 时默认 POST
	if method == "" {
		if data != "" {
			method = http.MethodPost
		} else {
			method = http.MethodGet
		}
	}
	method = strings.ToUpper(method)

	// 请求模板只解析一次；每个 worker 通过 Clone 复制，避免重复解析 URL 和头。
	template, err := http.NewRequest(method, url, nil)
	if err != nil {
		fmt.Printf("  请求构造失败: %v\n", err)
		os.Exit(exitUsage)
	}
	for _, h := range headers {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		idx := strings.Index(h, ":")
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(h[:idx])
		val := strings.TrimSpace(h[idx+1:])
		if strings.EqualFold(key, "Host") {
			// Go 忽略 Header 里的 Host, 覆盖请求 Host 必须设置 req.Host
			template.Host = val
			continue
		}
		template.Header.Set(key, val)
	}
	if data != "" {
		template.ContentLength = int64(len(data))
		template.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(data)), nil
		}
		if template.Header.Get("Content-Type") == "" {
			template.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	if template.Header.Get("User-Agent") == "" {
		template.Header.Set("User-Agent", "port-test/"+version)
	}

	// 继承 Go 默认 Transport 的连接池、HTTP/2、TLS 握手超时等成熟配置，
	// 再按压测场景覆盖连接复用参数。
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ExpectContinueTimeout = time.Second
	transport.ForceAttemptHTTP2 = true
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	if keepAlive {
		maxIdle := concurrency
		if maxIdle < 256 {
			maxIdle = 256
		}
		if maxIdle > 65535 {
			maxIdle = 65535
		}
		transport.MaxIdleConns = maxIdle * 2
		transport.MaxIdleConnsPerHost = maxIdle
		transport.IdleConnTimeout = 90 * time.Second
	} else {
		// 关闭连接复用: 每次请求后断开, 模拟真实场景的短连接压测
		transport.DisableKeepAlives = true
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   time.Duration(timeoutSec) * time.Second,
		Transport: transport,
	}
	if !followRedirect {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}

	// 打印压测信息
	fmt.Printf("  目标: %s %s\n", method, url)
	fmt.Printf("  请求数: %d | 并发: %d", total, concurrency)
	if data != "" {
		fmt.Printf(" | 数据: %s", data)
	}
	if insecure {
		fmt.Print(" | 忽略证书")
	}
	if followRedirect {
		fmt.Print(" | 跟随重定向")
	}
	if keepAlive {
		fmt.Print(" | keep-alive")
	} else {
		fmt.Print(" | 短连接")
	}
	fmt.Println()
	fmt.Println("  ------------------------------------")

	var (
		wg          sync.WaitGroup
		next        int64
		workerStats = make([]benchWorkerStats, concurrency)
	)

	// 超大规模压测时对延迟做均匀采样，避免 O(total) 内存拖垮压测客户端。
	sampleStride := int64(1)
	if int64(total) > maxBenchLatencySamples {
		sampleStride = (int64(total) + maxBenchLatencySamples - 1) / maxBenchLatencySamples
	}
	latencyChunks := make([][]time.Duration, concurrency)
	startTime := time.Now()

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			stats := benchWorkerStats{}
			capHint := total/concurrency + 1
			if sampleStride > 1 {
				capHint = int(int64(capHint)/sampleStride) + 1
			}
			if capHint > 4096 {
				capHint = 4096
			}
			latencies := make([]time.Duration, 0, capHint)
			recordLatency := func(requestID int64, latency time.Duration) {
				if requestID%sampleStride == 0 {
					latencies = append(latencies, latency)
				}
			}

			for {
				requestID := atomic.AddInt64(&next, 1)
				if requestID > int64(total) {
					break
				}
				req := template.Clone(context.Background())
				if data != "" {
					req.Body = io.NopCloser(strings.NewReader(data))
				}

				reqStart := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					recordLatency(requestID, time.Since(reqStart))
					stats.networkErrors++
					stats.failed++
					continue
				}

				n, copyErr := io.Copy(io.Discard, resp.Body)
				closeErr := resp.Body.Close()
				latency := time.Since(reqStart)
				recordLatency(requestID, latency)
				stats.bytesIn += n
				if req.ContentLength > 0 {
					stats.bytesOut += req.ContentLength
				}
				if stats.statusCounts == nil {
					stats.statusCounts = make(map[int]int64)
				}
				stats.statusCounts[resp.StatusCode]++
				if copyErr != nil || closeErr != nil {
					stats.bodyErrors++
				}
				if resp.StatusCode < 200 || resp.StatusCode >= 300 {
					stats.non2xx++
				}
				if copyErr != nil || closeErr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
					stats.failed++
				} else {
					stats.success++
				}
			}
			latencyChunks[worker] = latencies
			workerStats[worker] = stats
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(startTime)

	// worker 内使用本地计数，结束后一次性合并，避免高 QPS 下的原子计数器争用。
	totals := benchWorkerStats{statusCounts: make(map[int]int64)}
	for _, stats := range workerStats {
		totals.success += stats.success
		totals.failed += stats.failed
		totals.networkErrors += stats.networkErrors
		totals.bodyErrors += stats.bodyErrors
		totals.non2xx += stats.non2xx
		totals.bytesIn += stats.bytesIn
		totals.bytesOut += stats.bytesOut
		for code, count := range stats.statusCounts {
			totals.statusCounts[code] += count
		}
	}

	// 合并各 worker 的本地延迟切片，消除全局 mutex 竞争。
	sampleCount := 0
	for _, chunk := range latencyChunks {
		sampleCount += len(chunk)
	}
	latencies := make([]time.Duration, 0, sampleCount)
	for _, chunk := range latencyChunks {
		latencies = append(latencies, chunk...)
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })

	var totalLatency time.Duration
	for _, l := range latencies {
		totalLatency += l
	}

	avgLatency := time.Duration(0)
	if len(latencies) > 0 {
		avgLatency = totalLatency / time.Duration(len(latencies))
	}

	percentile := func(p float64) time.Duration {
		if len(latencies) == 0 {
			return 0
		}
		idx := int(float64(len(latencies)-1) * p / 100.0)
		return latencies[idx]
	}

	// QPS 按完成的请求数（成功+失败）计算, 与主流压测工具一致;
	// 只算成功会在服务端大量 5xx 时严重低估实际吞吐
	qps := 0.0
	if elapsedSec := elapsed.Seconds(); elapsedSec > 0 {
		qps = float64(totals.success+totals.failed) / elapsedSec
	}

	fmt.Println("  压测结果:")
	fmt.Printf("    总请求: %d\n", total)
	fmt.Printf("    成功:   %d\n", totals.success)
	fmt.Printf("    失败:   %d\n", totals.failed)
	fmt.Printf("    网络错误: %d\n", totals.networkErrors)
	fmt.Printf("    响应体错误: %d\n", totals.bodyErrors)
	fmt.Printf("    非 2xx: %d\n", totals.non2xx)
	fmt.Printf("    耗时:   %v\n", elapsed.Round(time.Millisecond))
	fmt.Printf("    QPS:    %.1f\n", qps)
	fmt.Printf("    接收字节: %d\n", totals.bytesIn)
	fmt.Printf("    发送字节: %d\n", totals.bytesOut)
	if sampleStride > 1 {
		fmt.Printf("    延迟采样: %d/%d (每 %d 请求取 1 个)\n", sampleCount, total, sampleStride)
	}
	if len(latencies) > 0 {
		fmt.Printf("    平均延迟: %v\n", avgLatency.Round(time.Microsecond))
		fmt.Printf("    P50:      %v\n", percentile(50).Round(time.Microsecond))
		fmt.Printf("    P90:      %v\n", percentile(90).Round(time.Microsecond))
		fmt.Printf("    P99:      %v\n", percentile(99).Round(time.Microsecond))
	}
	printed := false
	codes := make([]int, 0, len(totals.statusCounts))
	for code := range totals.statusCounts {
		codes = append(codes, code)
	}
	sort.Ints(codes)
	for _, code := range codes {
		if !printed {
			fmt.Print("    状态码: ")
			printed = true
		} else {
			fmt.Print(", ")
		}
		fmt.Printf("%d:%d", code, totals.statusCounts[code])
	}
	if printed {
		fmt.Println()
	}
}
