package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// runDnsMode DNS 查询模式
// 用法:
//
//	port-test -dns example.com                    查询所有记录
//	port-test -dns example.com -type A            仅查询 A 记录
//	port-test -dns example.com -ip 8.8.8.8        指定 DNS 服务器
func runDnsMode(posArgs []string, dnsType, dnsServer string) {
	// 校验域名
	if len(posArgs) == 0 {
		fmt.Println("  错误: 请指定要查询的域名")
		fmt.Println("  用法: port-test -dns <domain> [-type <A|AAAA|MX|CNAME|TXT|NS>]")
		os.Exit(exitUsage)
	}
	domain := strings.TrimSpace(posArgs[0])
	if domain == "" {
		fmt.Println("  错误: 请指定要查询的域名")
		fmt.Println("  用法: port-test -dns <domain> [-type <A|AAAA|MX|CNAME|TXT|NS>]")
		os.Exit(exitUsage)
	}

	// 构造 Resolver（支持自定义 DNS 服务器）
	resolver := &net.Resolver{}
	if dnsServer != "" {
		// 支持带端口写法 (8.8.8.8:5353 / [::1]:5353)，不带端口时默认 53
		dnsAddr := dnsServer
		if _, _, err := net.SplitHostPort(dnsServer); err != nil {
			dnsAddr = net.JoinHostPort(strings.Trim(dnsServer, "[]"), "53")
		}
		resolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				// network 由解析器决定 (udp/tcp): TCP 用于响应截断时的重试, 不能强制 udp
				d := net.Dialer{Timeout: 5 * time.Second}
				return d.DialContext(ctx, network, dnsAddr)
			},
		}
	}

	// 确定查询类型（默认全部）
	queryAll := dnsType == ""
	if dnsType != "" {
		dnsType = strings.ToUpper(dnsType)
		// 校验记录类型, 避免无效值导致静默无输出
		switch dnsType {
		case "A", "AAAA", "MX", "CNAME", "TXT", "NS":
		default:
			fmt.Printf("  错误: 无效 DNS 记录类型 %q (支持: A/AAAA/MX/CNAME/TXT/NS)\n", dnsType)
			os.Exit(exitUsage)
		}
	}

	fmt.Printf("  域名: %s\n", domain)
	if dnsServer != "" {
		fmt.Printf("  服务器: %s\n", dnsServer)
	}
	fmt.Println("  ------------------------------------")

	// 每个查询独立 10s 超时: 防止 DNS 服务器无响应时长时间挂起。
	// 不能共用一个整体 ctx——默认全查 6 类时, 第一个查询挂满 10s 会导致
	// 其余查询瞬间以 context deadline exceeded 失败
	// 输出格式统一 "LABEL:  值" 同列对齐, 值多条时后续行缩进
	printRecords := func(label string, records []string, err error) {
		head := "  " + fmt.Sprintf("%-6s", label+":")
		if err != nil {
			fmt.Printf("%s ❌ %v\n", head, err)
			return
		}
		if len(records) == 0 {
			fmt.Printf("%s (无记录)\n", head)
			return
		}
		for i, r := range records {
			if i == 0 {
				fmt.Printf("%s %s\n", head, r)
			} else {
				fmt.Printf("  %6s   %s\n", "", r)
			}
		}
	}
	query := func(label string, fn func(ctx context.Context) ([]string, error)) {
		if !queryAll && dnsType != label {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		records, err := fn(ctx)
		printRecords(label, records, err)
	}

	// IP 类记录: 全查时 A/AAAA 共享同一次 LookupIPAddr 结果, 避免重复查询
	needA := queryAll || dnsType == "A"
	needAAAA := queryAll || dnsType == "AAAA"
	var aRecs, aaaaRecs []string
	var ipErr error
	if needA || needAAAA {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		ips, err := resolver.LookupIPAddr(ctx, domain)
		cancel()
		if err != nil {
			ipErr = err
		} else {
			for _, ip := range ips {
				if ip.IP.To4() != nil {
					aRecs = append(aRecs, ip.IP.String())
				} else {
					aaaaRecs = append(aaaaRecs, ip.IP.String())
				}
			}
		}
	}
	if needA {
		printRecords("A", aRecs, ipErr)
	}
	if needAAAA {
		printRecords("AAAA", aaaaRecs, ipErr)
	}

	// CNAME
	query("CNAME", func(ctx context.Context) ([]string, error) {
		cname, err := resolver.LookupCNAME(ctx, domain)
		if err != nil {
			return nil, err
		}
		cname = strings.TrimSuffix(cname, ".")
		// 无 CNAME 记录时 LookupCNAME 返回域名本身，视为无记录而非伪 CNAME
		// 同时检查带点和不带点的版本（兼容不同 DNS 服务器行为）
		domainNoDot := strings.TrimSuffix(domain, ".")
		if cname == domain || cname == domainNoDot {
			return []string{}, nil
		}
		return []string{cname}, nil
	})

	// MX 记录
	query("MX", func(ctx context.Context) ([]string, error) {
		records, err := resolver.LookupMX(ctx, domain)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, mx := range records {
			out = append(out, fmt.Sprintf("%-40s 优先级 %d", strings.TrimSuffix(mx.Host, "."), mx.Pref))
		}
		return out, nil
	})

	// TXT 记录
	query("TXT", func(ctx context.Context) ([]string, error) {
		return resolver.LookupTXT(ctx, domain)
	})

	// NS 记录
	query("NS", func(ctx context.Context) ([]string, error) {
		records, err := resolver.LookupNS(ctx, domain)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, ns := range records {
			out = append(out, strings.TrimSuffix(ns.Host, "."))
		}
		return out, nil
	})
}
