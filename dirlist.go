package main

import (
	"bytes"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	dirListCacheMaxBody = 4 << 20
	dirListCacheMaxKeys = 128
)

// dirListCacheTTL 控制目录列表的一致性窗口：热点目录复用渲染结果，
// 新增/删除文件最多在 TTL 后可见。可通过测试缩短该值验证失效行为。
var dirListCacheTTL = 2 * time.Second

type dirListCacheEntry struct {
	ready   chan struct{}
	body    []byte
	expires time.Time
}

type dirListCache struct {
	mu      sync.Mutex
	entries map[string]*dirListCacheEntry
	ttl     time.Duration
}

func newDirListCache(ttl time.Duration) *dirListCache {
	return &dirListCache{entries: make(map[string]*dirListCacheEntry), ttl: ttl}
}

// load 对同一个目录的并发回源做 singleflight，避免请求同时 ReadDir/Stat/渲染。
func (c *dirListCache) load(key string, build func() []byte) []byte {
	now := time.Now()
	c.mu.Lock()
	if entry := c.entries[key]; entry != nil {
		if entry.ready != nil {
			ready := entry.ready
			c.mu.Unlock()
			<-ready
			return entry.body
		}
		if now.Before(entry.expires) {
			body := entry.body
			c.mu.Unlock()
			return body
		}
		delete(c.entries, key)
	}

	// 限制缓存条目数；满时只清理过期项，不淘汰正在构建的条目。
	if len(c.entries) >= dirListCacheMaxKeys {
		for k, entry := range c.entries {
			if entry.ready == nil && !now.Before(entry.expires) {
				delete(c.entries, k)
			}
		}
	}
	if len(c.entries) >= dirListCacheMaxKeys {
		c.mu.Unlock()
		return build()
	}

	entry := &dirListCacheEntry{ready: make(chan struct{})}
	c.entries[key] = entry
	c.mu.Unlock()

	body := build()

	c.mu.Lock()
	ready := entry.ready
	entry.ready = nil
	if body != nil && len(body) <= dirListCacheMaxBody {
		entry.body = body
		entry.expires = time.Now().Add(c.ttl)
	} else {
		delete(c.entries, key)
	}
	close(ready)
	c.mu.Unlock()
	return body
}

// makeStaticFileHandler 包装 http.FileServer:
//   - 文件请求原样交给 FileServer(保留 Range 断点续传/HEAD/缓存协商)
//   - 目录请求渲染 nginx autoindex 风格的极简列表页(替代 FileServer 默认样式)
//
// urlPrefix 为该处理器对外暴露的 URL 前缀(根挂载为 "", /static 挂载为 "/static"),
// 仅用于页面标题显示; 列表内链接使用相对路径, 嵌套任意前缀均正确。
func makeStaticFileHandler(dirFS http.FileSystem, urlPrefix string) http.Handler {
	fileServer := http.FileServer(dirFS)
	listCache := newDirListCache(dirListCacheTTL)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 统一 nosniff: 列表页与文件下载均禁止 MIME 嗅探
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// 点文件防护: 路径任意层级含 . 开头的段一律拒绝(防误共享 .git/.ssh 等),
		// 与列表页过滤行为一致
		if hasDotSegment(r.URL.Path) {
			http.Error(w, "403 Forbidden", http.StatusForbidden)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/") {
			// 文件(或由 FileServer 做斜杠重定向的路径): 原样转发
			fileServer.ServeHTTP(w, r)
			return
		}
		// 目录: 缓存命中时连 ReadDir/Stat 都跳过；未命中才读取并渲染。
		// 打不开时回退 FileServer 的默认行为(403/404)。
		upath := path.Clean("/" + r.URL.Path)
		body := listCache.load(upath, func() []byte {
			f, err := dirFS.Open(upath)
			if err != nil {
				return nil
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil || !info.IsDir() {
				return nil
			}
			d, ok := f.(fs.ReadDirFile)
			if !ok {
				return nil
			}
			entries, err := d.ReadDir(-1)
			if err != nil {
				return nil
			}
			// 列表过滤点文件, 与直接访问拒绝行为一致
			filtered := entries[:0]
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".") {
					continue
				}
				filtered = append(filtered, e)
			}
			return buildDirList(urlPrefix, upath, filtered)
		})
		if body == nil {
			fileServer.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(body)
	})
}

// hasDotSegment 判断 URL 路径中是否存在以 "." 开头且长度大于 1 的段（包括 ".."）。
// 手写扫描避免 strings.Split 在高并发路径上分配切片。
func hasDotSegment(p string) bool {
	for i := 0; i < len(p); {
		start := i
		for i < len(p) && p[i] != '/' {
			i++
		}
		seg := p[start:i]
		if len(seg) > 1 && seg[0] == '.' {
			return true
		}
		if i < len(p) {
			i++
		}
	}
	return false
}

// buildDirList 渲染 nginx autoindex 风格的极简目录列表页。
func buildDirList(urlPrefix, dirPath string, entries []fs.DirEntry) []byte {
	// 目录在前, 同类按名称排序
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		ad, bd := a.IsDir(), b.IsDir()
		if ad != bd {
			if ad {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name(), b.Name())
	})

	var b bytes.Buffer
	b.Grow(4096 + len(entries)*512)
	b.WriteString(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Index of `)
	b.WriteString(html.EscapeString(dirPath))
	b.WriteString(`</title>
<style>
body{font-family:-apple-system,"Segoe UI",Roboto,"PingFang SC","Microsoft YaHei",sans-serif;max-width:1200px;margin:40px auto;padding:0 16px;color:#24292f;background:#fff}
h1{font-size:15px;font-weight:600;color:#57606a;border-bottom:1px solid #d8dee4;padding-bottom:10px;font-family:ui-monospace,SFMono-Regular,Consolas,monospace;word-break:break-all;margin:0 0 12px}
table{width:100%;border-collapse:collapse;font-size:14px;display:block;overflow-x:auto;white-space:nowrap}
th{font-weight:400;color:#8b949e;text-align:left;padding:6px 8px;border-bottom:1px solid #d8dee4}
td{padding:6px 8px;border-bottom:1px solid #f6f8fa;white-space:nowrap}
td.name{white-space:normal;word-break:break-all}
.num{text-align:right;color:#57606a;font-variant-numeric:tabular-nums}
a{color:#0969da;text-decoration:none}
a:hover{text-decoration:underline}
a.dir::after{content:"/";color:#8b949e}
footer{margin-top:16px;font-size:12px;color:#8b949e}
.ops{white-space:nowrap;text-align:right;width:170px}
.ops button{font:12px/1 ui-monospace,SFMono-Regular,Consolas,monospace;color:#57606a;background:#f6f8fa;border:1px solid #d8dee4;border-radius:4px;padding:2px 7px;cursor:pointer;margin-left:4px}
.ops button:hover{color:#0969da;border-color:#0969da;background:#fff}
.ops button.ok{color:#1a7f37;border-color:#1a7f37}
@media (max-width: 768px) {
  body{max-width:100%;margin:20px auto;padding:0 12px}
  th,.num{display:none}
  table{display:block}
  tr{display:block;margin-bottom:12px;border:1px solid #d8dee4;border-radius:4px;padding:8px}
  td{display:block;border-bottom:none;padding:4px 0}
  td.name{font-weight:600}
  .ops{position:static;margin-top:8px}
  .ops button{display:inline-block;margin:2px;font-size:11px;padding:3px 6px}
}
@media (max-width: 480px) {
  body{padding:0 8px;margin:12px auto}
  h1{font-size:14px}
  table{font-size:13px}
}
</style>
</head>
<body>
<h1>Index of `)
	b.WriteString(html.EscapeString(urlPrefix + dirPath))
	b.WriteString(`</h1>
<table>
<tr><th style="width:50%">Name</th><th class="num">Size</th><th class="num" style="width:145px">Modified</th><th class="ops">Copy</th></tr>
`)
	// 非根目录显示返回上级
	if dirPath != "/" {
		b.WriteString(`<tr><td class="name"><a href="../">&#8592; ..</a></td><td class="num">-</td><td class="num">-</td></tr>`)
	}
	for _, e := range entries {
		name := e.Name()
		href := url.PathEscape(name)
		if e.IsDir() {
			href += "/"
		}
		size, mod := "-", ""
		if info, err := e.Info(); err == nil {
			if !e.IsDir() {
				size = formatBytes(info.Size())
			}
			mod = info.ModTime().Format("2006-01-02 15:04")
		}
		b.WriteString(`<tr><td class="name">`)
		b.WriteString(fileIcon(name, e.IsDir()))
		b.WriteString(` <a class="`)
		if e.IsDir() {
			b.WriteString("dir")
		}
		b.WriteString(`" href="`)
		// PathEscape 不编码 &(URL path 合法字符), 但放入 HTML 属性必须转义为 &amp;
		b.WriteString(html.EscapeString(href))
		b.WriteString(`">`)
		b.WriteString(html.EscapeString(name))
		b.WriteString(`</a></td><td class="num">`)
		b.WriteString(size)
		b.WriteString(`</td><td class="num">`)
		b.WriteString(mod)
		b.WriteString(`</td>`)
		if e.IsDir() {
			b.WriteString(`<td class="ops"></td>`)
		} else {
			// 一键复制: curl 下载 / wget 下载 / 下载并运行; 命令由前端按当前访问地址生成
			b.WriteString(`<td class="ops">`)
			for _, k := range []string{"curl", "wget", "run"} {
				b.WriteString(`<button type="button" title="复制 `)
				switch k {
				case "curl":
					b.WriteString(`curl 下载命令`)
				case "wget":
					b.WriteString(`wget 下载命令`)
				case "run":
					b.WriteString(`下载并运行命令(curl+chmod+执行)`)
				}
				b.WriteString(`" onclick="cp(this,'`)
				b.WriteString(k)
				b.WriteString(`')">`)
				b.WriteString(k)
				b.WriteString("</button>")
			}
			b.WriteString(`</td>`)
		}
		b.WriteString("</tr>")
	}
	b.WriteString(`</table>
<footer>port-test v`)
	b.WriteString(version)
	b.WriteString(` download station</footer>
<script>
function shq(s){return "'"+String(s).replace(/'/g,"'\\''")+"'";}
function closestTr(el){while(el&&el.tagName!=='TR'){el=el.parentNode;}return el;}
function legacyCopy(t){
  var ta=document.createElement('textarea');
  ta.value=t;ta.style.position='fixed';ta.style.opacity='0';
  document.body.appendChild(ta);ta.focus();ta.select();
  var ok=false;try{ok=document.execCommand('copy');}catch(e){}
  document.body.removeChild(ta);return ok;
}
function absUrl(href){
  try{return new URL(href,location.href).href;}catch(e){}
  var o=location.protocol+'//'+location.host;
  if(href.charAt(0)==='/')return o+href;
  return o+location.pathname.replace(/[^\/]*$/,'')+href;
}
function cp(btn,kind){
  var tr=closestTr(btn);if(!tr)return;
  var a=tr.querySelector('td.name a');
  var raw=a.getAttribute('href').split('/').pop();
  var name;try{name=decodeURIComponent(raw);}catch(e){name=raw;}
  var url=absUrl(a.getAttribute('href'));
  var q=shq,cmd;
  if(kind==='curl')cmd='curl -f -o '+q(name)+' '+q(url);
  else if(kind==='wget')cmd='wget -O '+q(name)+' '+q(url);
  else cmd='curl -f -o '+q(name)+' '+q(url)+' && chmod +x '+q(name)+' && '+q('./'+name);
  var okFn=function(){done(btn);},badFn=function(){prompt('复制失败, 请手动复制:',cmd);};
  if(navigator.clipboard&&window.isSecureContext&&navigator.clipboard.writeText){
    navigator.clipboard.writeText(cmd).then(okFn,function(){legacyCopy(cmd)?okFn():badFn();});
  }else{
    // IE11 等老浏览器: 同步回退, 不依赖 Promise
    legacyCopy(cmd)?okFn():badFn();
  }
}
function done(btn){
  var t=btn.textContent;btn.textContent='✓';btn.classList.add('ok');
  setTimeout(function(){btn.textContent=t;btn.classList.remove('ok');},800);
}
</script>
</body>
</html>`)

	return b.Bytes()
}

// formatBytes 字节数人性化显示 (B/KB/MB/GB...)
func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// fileIcon 按文件后缀返回 emoji 图标, 纯文本实现无需额外资源
func fileIcon(name string, isDir bool) string {
	if isDir {
		return "📁"
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".bmp", ".webp", ".svg", ".ico":
		return "🖼️"
	case ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".flv", ".webm", ".m4v":
		return "🎬"
	case ".mp3", ".wav", ".flac", ".aac", ".ogg", ".m4a", ".wma":
		return "🎵"
	case ".zip", ".rar", ".7z", ".tar", ".gz", ".bz2", ".xz", ".tgz", ".iso", ".img":
		return "📦"
	case ".pdf":
		return "📕"
	case ".doc", ".docx":
		return "📘"
	case ".xls", ".xlsx", ".csv":
		return "📊"
	case ".ppt", ".pptx":
		return "📙"
	case ".exe", ".msi", ".apk", ".dmg", ".deb", ".rpm", ".appimage":
		return "⚙️"
	case ".bin", ".so", ".dll", ".dylib":
		return "🔧"
	case ".go", ".py", ".js", ".ts", ".c", ".h", ".cpp", ".java", ".rs", ".sh", ".bat", ".ps1":
		return "💻"
	case ".html", ".css", ".xml", ".json", ".yml", ".yaml", ".toml", ".ini", ".conf":
		return "🧾"
	case ".md", ".txt", ".log":
		return "📝"
	case ".sql", ".db", ".sqlite":
		return "🗄️"
	default:
		return "📄"
	}
}
