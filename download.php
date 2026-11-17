<?php
/**
 * Port Test Tool - 下载站 PHP 单文件版
 *
 * 用法: 把本文件放入要共享的目录, 通过 http://<host>/download.php 访问。
 *       同目录的其他文件即可被浏览和下载, 支持 Range 断点续传(大文件/多线程)。
 *
 * 兼容: PHP 5.2+, 尽力兼容 PHP 4(无 scandir/__DIR__ 等新特性的写法)。
 *
 * 安全设计:
 *   1. 所有路径经 realpath 归一化后强制前缀校验, 只能访问根目录内的文件(防 ../ 越权)
 *   2. 过滤 NULL 字节(防 PHP<5.3.4 的路径截断漏洞)
 *   3. 默认隐藏点开头文件(防误共享 .htaccess/.ssh 等)
 *   4. 下载一律经本脚本以 attachment 头输出, 不暴露原始 URL,
 *      根目录内的 .php 也不会被执行
 *   5. 输出全部经 htmlspecialchars 转义(防 XSS); 文件名按 RFC 5987 编码(防头注入)
 *
 * 版本 1.6.0 (与 port-test 主程序版本规则同步)
 */

// ==================== 配置 ====================

// 共享根目录: 默认为本文件所在目录; 也可改为绝对路径, 如 'D:/share' 或 '/data/share'
$GLOBALS['ROOT_DIR'] = dirname(__FILE__);

// 是否隐藏以 . 开头的文件/目录(强烈建议保持 true)
$GLOBALS['HIDE_DOTFILES'] = true;

// 页面标题
$GLOBALS['PAGE_TITLE'] = 'Download Station';

// ==================== 运行 ====================

error_reporting(E_ALL & ~E_NOTICE & ~E_DEPRECATED);
@set_time_limit(0);
// 关闭全部输出缓冲, 大文件下载必需
while (ob_get_level() > 0) { @ob_end_clean(); }

/**
 * 将相对路径安全解析为根目录内的绝对路径, 越权(逃出根目录)时返回 false
 */
function safeResolve($root, $rel)
{
    $rel = str_replace('\\', '/', (string)$rel);
    if (strpos($rel, "\0") !== false) {   // NULL 字节截断防护
        return false;
    }
    $rel  = ltrim($rel, '/');
    $full = $root . DIRECTORY_SEPARATOR . str_replace('/', DIRECTORY_SEPARATOR, $rel);
    $real = @realpath($full);
    if ($real === false) {
        return false;
    }
    $rootReal = @realpath($root);
    if ($rootReal === false) {
        return false;
    }
    $rootReal = rtrim($rootReal, '/\\') . DIRECTORY_SEPARATOR;
    // 严格前缀校验: 加分隔符再比较, 避免 /root2 误匹配 /root
    if (strpos($real . DIRECTORY_SEPARATOR, $rootReal) !== 0) {
        return false;
    }
    return $real;
}

/**
 * 列出目录内容: 目录在前, 同类按名称排序; 失败返回 false
 */
function listDir($dir)
{
    $dh = @opendir($dir);
    if (!$dh) {
        return false;
    }
    $dirs  = array();
    $files = array();
    while (false !== ($name = readdir($dh))) {
        if ($name === '.' || $name === '..') {
            continue;
        }
        if ($GLOBALS['HIDE_DOTFILES'] && $name[0] === '.') {
            continue;
        }
        if (@is_dir($dir . DIRECTORY_SEPARATOR . $name)) {
            $dirs[] = $name;
        } else {
            $files[] = $name;
        }
    }
    closedir($dh);
    sort($dirs);
    sort($files);
    return array_merge($dirs, $files);
}

/**
 * 按文件后缀返回 emoji 图标(与 port-test 主程序列表页一致)
 */
function fileIcon($name, $isDir)
{
    if ($isDir) {
        return '📁';
    }
    $ext = strtolower(strrchr($name, '.'));
    switch ($ext) {
        case '.jpg': case '.jpeg': case '.png': case '.gif': case '.bmp': case '.webp': case '.svg': case '.ico':
            return '🖼️';
        case '.mp4': case '.mkv': case '.avi': case '.mov': case '.wmv': case '.flv': case '.webm': case '.m4v':
            return '🎬';
        case '.mp3': case '.wav': case '.flac': case '.aac': case '.ogg': case '.m4a': case '.wma':
            return '🎵';
        case '.zip': case '.rar': case '.7z': case '.tar': case '.gz': case '.bz2': case '.xz': case '.tgz': case '.iso': case '.img':
            return '📦';
        case '.pdf':
            return '📕';
        case '.doc': case '.docx':
            return '📘';
        case '.xls': case '.xlsx': case '.csv':
            return '📊';
        case '.ppt': case '.pptx':
            return '📙';
        case '.exe': case '.msi': case '.apk': case '.dmg': case '.deb': case '.rpm': case '.appimage':
            return '⚙️';
        case '.bin': case '.so': case '.dll': case '.dylib':
            return '🔧';
        case '.go': case '.py': case '.js': case '.ts': case '.c': case '.h': case '.cpp': case '.java': case '.rs': case '.sh': case '.bat': case '.ps1':
            return '💻';
        case '.html': case '.css': case '.xml': case '.json': case '.yml': case '.yaml': case '.toml': case '.ini': case '.conf':
            return '🧾';
        case '.md': case '.txt': case '.log':
            return '📝';
        case '.sql': case '.db': case '.sqlite':
            return '🗄️';
        default:
            return '📄';
    }
}

/**
 * 字节数人性化显示 (B/KB/MB/GB...)
 */
function formatBytes($n)
{
    if ($n < 1024) {
        return $n . ' B';
    }
    $units = array('KB', 'MB', 'GB', 'TB', 'PB');
    $i = -1;
    for ($v = $n; $v >= 1024 && $i < count($units) - 1; $v /= 1024) {
        $i++;
    }
    return round($v, 1) . ' ' . $units[$i];
}

/**
 * 以 attachment 方式输出文件, 支持 Range 断点续传
 */
function sendFile($file, $name)
{
    $size = @filesize($file);
    if ($size === false || $size < 0) {
        header('HTTP/1.1 404 Not Found');
        echo 'File not found.';
        exit;
    }
    $start   = 0;
    $end     = $size - 1;
    $partial = false;
    // 多段 Range(bytes=0-1,5-9)不支持: 直接按 200 全量返回, 避免错误的 206
    if (isset($_SERVER['HTTP_RANGE']) && strpos($_SERVER['HTTP_RANGE'], ',') === false
        && preg_match('/bytes=(\d*)-(\d*)/', $_SERVER['HTTP_RANGE'], $m)) {
        if ($m[1] === '' && $m[2] !== '') {
            // 后缀 Range(bytes=-N): 返回最后 N 字节(与 curl -r -N / Go 版语义一致)
            $n = intval($m[2]);
            if ($n <= 0 || $size === 0) {
                header('HTTP/1.1 416 Requested Range Not Satisfiable');
                header('Content-Range: bytes */' . $size);
                exit;
            }
            $start = $n >= $size ? 0 : $size - $n;
            $end   = $size - 1;
        } else {
            if ($m[1] !== '') {
                $start = intval($m[1]);
            }
            if ($m[2] !== '') {
                $end = intval($m[2]);
                if ($end > $size - 1) {
                    $end = $size - 1;
                }
            }
        }
        if ($start > $end || $start >= $size) {
            header('HTTP/1.1 416 Requested Range Not Satisfiable');
            header('Content-Range: bytes */' . $size);
            exit;
        }
        $partial = true;
    }

    // 文件名: ASCII 回退 + RFC 5987 UTF-8 扩展, 防止头注入
    $ascii = preg_replace('/[^A-Za-z0-9._-]/', '_', $name);
    if ($ascii === '' || $ascii === false) {
        $ascii = 'download';
    }
    header('Content-Type: application/octet-stream');
    header('X-Content-Type-Options: nosniff');
    header('Content-Disposition: attachment; filename="' . $ascii . '"; filename*=UTF-8\'\'' . rawurlencode($name));
    header('Accept-Ranges: bytes');
    header('Expires: 0');
    header('Cache-Control: must-revalidate');
    header('Content-Length: ' . ($end - $start + 1));
    if ($partial) {
        header('HTTP/1.1 206 Partial Content');
        header('Content-Range: bytes ' . $start . '-' . $end . '/' . $size);
    } else {
        header('HTTP/1.1 200 OK');
    }

    $fp = @fopen($file, 'rb');
    if (!$fp) {
        exit;
    }
    if ($start > 0) {
        @fseek($fp, $start);
    }
    $remaining = $end - $start + 1;
    $chunk     = 512 * 1024;
    while (!feof($fp) && $remaining > 0) {
        $data = @fread($fp, $remaining < $chunk ? $remaining : $chunk);
        if ($data === false || $data === '') {
            break;
        }
        echo $data;
        $remaining -= strlen($data);
        @flush();
    }
    @fclose($fp);
    exit;
}

/**
 * 渲染目录列表页
 */
function renderList($rootReal, $rel, $realDir)
{
    header('Content-Type: text/html; charset=utf-8');
    header('X-Content-Type-Options: nosniff');

    $entries = listDir($realDir);
    if ($entries === false) {
        header('HTTP/1.1 403 Forbidden');
        echo '<h1>403 Forbidden</h1>';
        exit;
    }

    $e     = function ($s) { return htmlspecialchars($s, ENT_QUOTES); };
    $title = $GLOBALS['PAGE_TITLE'] . ' - /' . $rel;

    // 面包屑: 按层级拆分, 每级都可点击
    $crumbs = '<a href="?path=">' . $e($GLOBALS['PAGE_TITLE']) . '</a>';
    $acc    = '';
    $parts  = $rel === '' ? array() : explode('/', rtrim($rel, '/'));
    foreach ($parts as $p) {
        $acc    .= $p . '/';
        $crumbs .= ' / <a href="?path=' . rawurlencode($acc) . '">' . $e(rtrim($p, '/')) . '</a>';
    }
    // 当前层级的链接前缀(用于子条目)
    $prefix = $acc;

    echo '<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>', $e($title), '</title>
<style>
body{font-family:-apple-system,"Segoe UI",Roboto,"PingFang SC","Microsoft YaHei",sans-serif;max-width:860px;margin:40px auto;padding:0 16px;color:#24292f;background:#fff}
h1{font-size:15px;font-weight:600;color:#57606a;border-bottom:1px solid #d8dee4;padding-bottom:10px;font-family:ui-monospace,SFMono-Regular,Consolas,monospace;word-break:break-all;margin:0 0 12px}
table{width:100%;border-collapse:collapse;font-size:14px;display:block;overflow-x:auto;white-space:nowrap}
th{font-weight:400;color:#8b949e;text-align:left;padding:6px 8px;border-bottom:1px solid #d8dee4}
td{padding:6px 8px;border-bottom:1px solid #f6f8fa;white-space:nowrap}
td.name{white-space:normal;word-break:break-all}
.num{text-align:right;color:#57606a;font-variant-numeric:tabular-nums}
a{color:#0969da;text-decoration:none}
a:hover{text-decoration:underline}
.ops{white-space:nowrap;text-align:right;width:170px}
.ops button{font:12px/1 ui-monospace,SFMono-Regular,Consolas,monospace;color:#57606a;background:#f6f8fa;border:1px solid #d8dee4;border-radius:4px;padding:2px 7px;cursor:pointer;margin-left:4px}
.ops button:hover{color:#0969da;border-color:#0969da;background:#fff}
.ops button.ok{color:#1a7f37;border-color:#1a7f37}
footer{margin-top:16px;font-size:12px;color:#8b949e}
</style>
</head>
<body>
<h1>', $crumbs, '</h1>
<table>
<tr><th style="width:50%">Name</th><th class="num">Size</th><th class="num" style="width:145px">Modified</th><th class="ops">Copy</th></tr>
';
    // 返回上级
    if ($rel !== '') {
        $parent = '';
        $pos    = strrpos(rtrim($rel, '/'), '/');
        if ($pos !== false) {
            $parent = substr($rel, 0, $pos + 1);
        }
        echo '<tr><td class="name"><a href="?path=', rawurlencode($parent), '">&#8592; ..</a></td><td class="num">-</td><td class="num">-</td></tr>';
    }
    foreach ($entries as $name) {
        $full  = $realDir . DIRECTORY_SEPARATOR . $name;
        $isDir = @is_dir($full);
        $size  = '-';
        $mod   = '';
        $mtime = @filemtime($full);
        if ($mtime !== false) {
            $mod = date('Y-m-d H:i', $mtime);
        }
        if (!$isDir) {
            $fs = @filesize($full);
            if ($fs !== false) {
                $size = formatBytes($fs);
            }
        }
        echo '<tr><td class="name">', fileIcon($name, $isDir),
             ' <a href="?path=', rawurlencode($prefix . $name . ($isDir ? '/' : '')), '">', $e($name),
             $isDir ? '/' : '', '</a></td><td class="num">', $size,
             '</td><td class="num">', $mod, '</td>';
        if (!$isDir) {
            echo '<td class="ops">',
                 '<button type="button" title="复制 curl 下载命令" onclick="cp(this,\'curl\')">curl</button>',
                 '<button type="button" title="复制 wget 下载命令" onclick="cp(this,\'wget\')">wget</button>',
                 '<button type="button" title="复制 下载并运行命令(curl+chmod+执行)" onclick="cp(this,\'run\')">run</button>',
                 '</td>';
        }
        echo '</tr>';
    }
    echo '</table>
<footer>port-test v1.6.0 download station (PHP)</footer>
<script>
function shq(s){return "\'"+String(s).replace(/\'/g,"\'\\\\\'\'")+"\'";}
function closestTr(el){while(el&&el.tagName!==\'TR\'){el=el.parentNode;}return el;}
function legacyCopy(t){
  var ta=document.createElement(\'textarea\');
  ta.value=t;ta.style.position=\'fixed\';ta.style.opacity=\'0\';
  document.body.appendChild(ta);ta.focus();ta.select();
  var ok=false;try{ok=document.execCommand(\'copy\');}catch(e){}
  document.body.removeChild(ta);return ok;
}
function absUrl(href){
  try{return new URL(href,location.href).href;}catch(e){}
  var o=location.protocol+\'//\'+location.host;
  if(href.charAt(0)===\'/\')return o+href;
  return o+location.pathname.replace(/[^\/]*$/,\'\')+href;
}
function cp(btn,kind){
  var tr=closestTr(btn);if(!tr)return;
  var a=tr.querySelector(\'td.name a\');
  var raw=a.getAttribute(\'href\').replace(/^.*path=/,\'\');
  var rel;try{rel=decodeURIComponent(raw);}catch(e){rel=raw;}
  rel=rel.replace(/\/$/,\'\');
  var name=rel.split(\'/\').pop();
  var url=absUrl(location.pathname+\'?path=\'+raw);
  var q=shq,cmd;
  if(kind===\'curl\')cmd=\'curl -f -o \'+q(name)+\' \'+q(url);
  else if(kind===\'wget\')cmd=\'wget -O \'+q(name)+\' \'+q(url);
  else cmd=\'curl -f -o \'+q(name)+\' \'+q(url)+\' && chmod +x \'+q(name)+\' && \'+q(\'./\'+name);
  var okFn=function(){done(btn);},badFn=function(){prompt(\'复制失败, 请手动复制:\',cmd);};
  if(navigator.clipboard&&window.isSecureContext&&navigator.clipboard.writeText){
    navigator.clipboard.writeText(cmd).then(okFn,function(){legacyCopy(cmd)?okFn():badFn();});
  }else{
    legacyCopy(cmd)?okFn():badFn();
  }
}
function done(btn){
  var t=btn.textContent;btn.textContent=\'✓\';btn.classList.add(\'ok\');
  setTimeout(function(){btn.textContent=t;btn.classList.remove(\'ok\');},1200);
}
</script>
</body>
</html>';
    exit;
}

// ==================== 入口 ====================

$rootReal = @realpath($GLOBALS['ROOT_DIR']);
if ($rootReal === false) {
    header('HTTP/1.1 500 Internal Server Error');
    echo 'Root directory invalid.';
    exit;
}

$rel  = isset($_GET['path']) ? $_GET['path'] : '';
$real = safeResolve($rootReal, $rel);
if ($real === false) {
    header('HTTP/1.1 403 Forbidden');
    echo '<h1>403 Forbidden</h1><p>Path outside root or not found.</p>';
    exit;
}

// 点文件防护: 与列表过滤保持一致, 直接拼 URL 访问也拒绝(防误共享 .ssh/.htaccess 等)。
// 逐级检查: 点目录下的文件(.git/config)同样拒绝, 不能只看 basename
$basename = basename(str_replace('\\', '/', $rel));
if ($GLOBALS['HIDE_DOTFILES']) {
    foreach (explode('/', str_replace('\\', '/', $rel)) as $seg) {
        if ($seg !== '' && $seg[0] === '.') {
            header('HTTP/1.1 403 Forbidden');
            echo '<h1>403 Forbidden</h1><p>Dot files are hidden.</p>';
            exit;
        }
    }
}

if (@is_dir($real)) {
    renderList($rootReal, $rel, $real);
} else {
    if ($basename === '') {
        header('HTTP/1.1 403 Forbidden');
        exit;
    }
    sendFile($real, $basename);
}
