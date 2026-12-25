// 本文件封装在已预留远端 Bash 中执行的预检、校验、原子发布、定向清理与工具启动脚本。
package zmodem

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"whos-typing/internal/control"
	"whos-typing/internal/hostidentity"
)

// DemuxReader 抽象来自远端 PTY 分流器的协议读取流。
type DemuxReader interface {
	io.Reader
	WaitHandshake(ctx context.Context) error
	ToolExit() (int, bool)
	Close()
}

// RemoteSession 抽象一个已预留的 remote_attach Bash 会话，解耦 internal/zmodem 与 internal/shell。
type RemoteSession interface {
	SessionID() string
	InitialIdentity() hostidentity.Identity
	VerifyIdentity(ctx context.Context, expect string, requireExpectIfUnknown bool) (hostidentity.Identity, error)
	CheckBound() error
	TakenOver() bool
	IsRemoteReady() bool
	MarkRemoteNotReady()
	CancelCh() <-chan struct{}
	RunRemoteCommand(ctx context.Context, command string, silent bool) (stdout []byte, exitCode int, sent bool, err error)
	StartDemux(nonce string, expectFrame uint8) (DemuxReader, error)
	StopDemux()
	WriteTransfer(ctx context.Context, p []byte) error
	WriteTransferCancel(ctx context.Context) error
}

// RemoteTargetPrep 记录远端目标预检与独占 0700 临时目录结果。
type RemoteTargetPrep struct {
	TargetPath       string
	TargetExists     bool
	TargetDev        uint64
	TargetIno        uint64
	TempDir          string
	TempDirDev       uint64
	TempDirIno       uint64
	TempDirUncertain bool   // 预检命令已发出但回执丢失，无法确认 mktemp 是否已创建临时目录
	TempDirPattern   string // 含本次请求 ID 的可定位临时目录前缀模式，供人工核查
	Tool             ToolInfo
	HashTool         string
	PublishPrim      string // "python3" 或 "gnu"
	MachineID        string
}

// RemoteSourcePrep 记录远端源端预检与源文件快照结果。
type RemoteSourcePrep struct {
	Snapshot FileSnapshot
	Tool     ToolInfo
	HashTool string
}

// b64Cmd 用固定解码器把脚本和参数作为纯数据传入远端 Bash，防止路径含特殊字符或前导横线被解释为命令/选项。
func b64Cmd(script string, args ...string) string {
	var b strings.Builder
	b.WriteString(`__wt_zm_dec(){ local t; t=$(printf '%s' "$1" | command base64 -d 2>/dev/null && printf .) || t=$(printf '%s' "$1" | command base64 -D 2>/dev/null && printf .) || return 1; printf '%s' "${t%.}"; }; `)
	b.WriteString(`__wt_zm_run(){ local s; s=$(__wt_zm_dec "$1") || return 125; shift; local a=() x; for x in "$@"; do a+=("$(__wt_zm_dec "$x")"); done; "${BASH:-bash}" -c "$s" -- "${a[@]}"; }; `)
	b.WriteString(`__wt_zm_run '`)
	b.WriteString(base64.StdEncoding.EncodeToString([]byte(script)))
	b.WriteByte('\'')
	for _, arg := range args {
		b.WriteString(" '")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(arg)))
		b.WriteByte('\'')
	}
	b.WriteString(`; __wt_zm_rc=$?; unset -f __wt_zm_dec __wt_zm_run; (exit "$__wt_zm_rc")`)
	return b.String()
}

// parseTaggedLines 从远端命令输出中提取带唯一随机前缀的键值行（忽略无关终端噪声）。
func parseTaggedLines(out []byte, tag string) map[string]string {
	prefix := tag + ":"
	res := make(map[string]string)
	for _, rawLine := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
		idx := strings.Index(rawLine, prefix)
		if idx < 0 {
			continue
		}
		kv := rawLine[idx+len(prefix):]
		if k, v, ok := strings.Cut(kv, "="); ok {
			res[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return res
}

const remotePreflightSourceScript = `
set -u
TAG="$1"
SRC="$2"
emit(){ printf '%s:%s=%s\n' "$TAG" "$1" "$2"; }

TOOL=""
for c in sz lsz; do
  if p=$(command -v "$c" 2>/dev/null); then TOOL="$p"; break; fi
done
if [ -z "$TOOL" ]; then
  emit ERR "远端缺少发送工具 sz/lsz"
  exit 10
fi
VER=$("$TOOL" --version 2>&1 | head -n 1 | tr -d '\r\n')
emit TOOL "$TOOL"
emit VER "$VER"

HASH_TOOL=""
if command -v sha256sum >/dev/null 2>&1; then HASH_TOOL="sha256sum"
elif command -v shasum >/dev/null 2>&1; then HASH_TOOL="shasum"
elif command -v python3 >/dev/null 2>&1; then HASH_TOOL="python3"
elif command -v openssl >/dev/null 2>&1; then HASH_TOOL="openssl"
else
  emit ERR "远端缺少 SHA-256 校验工具（sha256sum/shasum/python3/openssl）"
  exit 11
fi
emit HASH_TOOL "$HASH_TOOL"

if [ -L "$SRC" ]; then
  emit ERR "远端源路径为符号链接，已拒绝"
  exit 12
fi
if [ ! -e "$SRC" ]; then
  emit ERR "远端源文件不存在"
  exit 13
fi
if [ ! -f "$SRC" ]; then
  emit ERR "远端源路径不是普通文件"
  exit 14
fi
if [ ! -r "$SRC" ]; then
  emit ERR "远端源文件无读取权限"
  exit 15
fi

if command -v python3 >/dev/null 2>&1; then
  META=$(python3 -c '
import os, sys, hashlib, stat
p = sys.argv[1]
st = os.lstat(p)
if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
    sys.exit(21)
h = hashlib.sha256()
with open(p, "rb") as f:
    while True:
        b = f.read(65536)
        if not b: break
        h.update(b)
print(f"{st.st_dev} {st.st_ino} {st.st_size} {st.st_mtime_ns} {h.hexdigest()}")
' "$SRC" 2>/dev/null) || { emit ERR "读取远端源文件元信息或摘要失败"; exit 16; }
  read -r DEV INO SIZE MTIME SHA <<<"$META"
else
  if STAT_OUT=$(stat -c '%d %i %s %Y' -- "$SRC" 2>/dev/null); then
    read -r DEV INO SIZE MTIME <<<"$STAT_OUT"
  elif STAT_OUT=$(stat -f '%d %i %z %m' -- "$SRC" 2>/dev/null); then
    read -r DEV INO SIZE MTIME <<<"$STAT_OUT"
  else
    emit ERR "远端无法读取文件 stat 元信息"
    exit 16
  fi
  case "$HASH_TOOL" in
    sha256sum) SHA=$(sha256sum -- "$SRC" 2>/dev/null | awk '{print $1}') ;;
    shasum) SHA=$(shasum -a 256 -- "$SRC" 2>/dev/null | awk '{print $1}') ;;
    openssl) SHA=$(openssl dgst -sha256 "$SRC" 2>/dev/null | awk '{print $NF}') ;;
  esac
  if [ -z "${SHA-}" ]; then
    emit ERR "计算远端源文件 SHA-256 失败"
    exit 17
  fi
fi

MID=""
if [ -r /etc/machine-id ]; then
  MID=$(head -n 1 /etc/machine-id 2>/dev/null | tr -cd 'a-zA-Z0-9_-')
fi
if [ -z "$MID" ]; then
  MID=$(hostname 2>/dev/null || uname -n 2>/dev/null || true)
fi
emit DEV "$DEV"
emit INO "$INO"
emit SIZE "$SIZE"
emit MTIME "$MTIME"
emit SHA "$SHA"
emit MID "$MID"
emit OK "1"
`

// RemotePreflightSource 在已预留远端会话检查 sz、校验工具、普通可读源文件及初始摘要快照。
func RemotePreflightSource(ctx context.Context, sess RemoteSession, remotePath, tag string) (RemoteSourcePrep, error) {
	pCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, code, _, err := sess.RunRemoteCommand(pCtx, b64Cmd(remotePreflightSourceScript, tag, remotePath), true)
	kv := parseTaggedLines(out, tag)
	if err != nil {
		return RemoteSourcePrep{}, fmt.Errorf("远端源预检执行失败: %w", err)
	}
	if code != 0 || kv["OK"] != "1" {
		msg := kv["ERR"]
		if msg == "" {
			msg = fmt.Sprintf("远端源预检失败（退出码 %d）", code)
		}
		return RemoteSourcePrep{}, errors.New(msg)
	}
	dev, _ := strconv.ParseUint(kv["DEV"], 10, 64)
	ino, _ := strconv.ParseUint(kv["INO"], 10, 64)
	size, err := strconv.ParseInt(kv["SIZE"], 10, 64)
	if err != nil || size < 0 || len(kv["SHA"]) != 64 {
		return RemoteSourcePrep{}, errors.New("远端源预检返回了不完整的元信息")
	}
	mtime, _ := strconv.ParseInt(kv["MTIME"], 10, 64)
	tool := ParseToolVersion("sz", kv["VER"])
	tool.Path = kv["TOOL"]
	return RemoteSourcePrep{
		Snapshot: FileSnapshot{
			Path:      remotePath,
			Name:      path.Base(remotePath),
			Dev:       dev,
			Ino:       ino,
			Size:      size,
			MtimeSec:  mtime,
			SHA256:    strings.ToLower(kv["SHA"]),
			MachineID: kv["MID"],
		},
		Tool:     tool,
		HashTool: kv["HASH_TOOL"],
	}, nil
}

// RemoteRecheckSource 传输结束后复核远端源文件身份、长度、修改时间和 SHA-256 未变化。
func RemoteRecheckSource(ctx context.Context, sess RemoteSession, initial FileSnapshot, tag string) error {
	now, err := RemotePreflightSource(ctx, sess, initial.Path, tag)
	if err != nil {
		return fmt.Errorf("远端源文件复核失败: %w", err)
	}
	if now.Snapshot.Dev != initial.Dev || now.Snapshot.Ino != initial.Ino ||
		now.Snapshot.Size != initial.Size || now.Snapshot.MtimeSec != initial.MtimeSec ||
		now.Snapshot.SHA256 != initial.SHA256 {
		return errors.New("远端源文件在传输期间发生变化，已中止发布")
	}
	return nil
}

const remotePreflightTargetScript = `
set -u
TAG="$1"
DST="$2"
OVERWRITE="$3"
REQID="$4"
emit(){ printf '%s:%s=%s\n' "$TAG" "$1" "$2"; }

TOOL=""
for c in rz lrz; do
  if p=$(command -v "$c" 2>/dev/null); then TOOL="$p"; break; fi
done
if [ -z "$TOOL" ]; then
  emit ERR "远端缺少接收工具 rz/lrz"
  exit 20
fi
VER=$("$TOOL" --version 2>&1 | head -n 1 | tr -d '\r\n')
emit TOOL "$TOOL"
emit VER "$VER"

HASH_TOOL=""
if command -v sha256sum >/dev/null 2>&1; then HASH_TOOL="sha256sum"
elif command -v shasum >/dev/null 2>&1; then HASH_TOOL="shasum"
elif command -v python3 >/dev/null 2>&1; then HASH_TOOL="python3"
elif command -v openssl >/dev/null 2>&1; then HASH_TOOL="openssl"
else
  emit ERR "远端缺少 SHA-256 校验工具（sha256sum/shasum/python3/openssl）"
  exit 21
fi
emit HASH_TOOL "$HASH_TOOL"

PUB_PRIM=""
if command -v python3 >/dev/null 2>&1; then
  PUB_PRIM="python3"
elif (ln --version 2>/dev/null | grep -qi GNU) && (mv --version 2>/dev/null | grep -qi GNU); then
  PUB_PRIM="gnu"
else
  emit ERR "远端缺少安全的原子发布原语（需要 python3 或 GNU ln -T/mv -T）"
  exit 22
fi
emit PUB_PRIM "$PUB_PRIM"

PARENT=$(dirname -- "$DST")
if [ ! -d "$PARENT" ]; then
  emit ERR "远端目标父目录不存在"
  exit 23
fi
if [ ! -x "$PARENT" ] || [ ! -w "$PARENT" ]; then
  emit ERR "远端目标父目录不可进入或不可写"
  exit 24
fi

EXISTS=0
TDEV=0
TINO=0
if [ -L "$DST" ]; then
  emit ERR "远端目标路径为符号链接，已拒绝"
  exit 25
fi
if [ -e "$DST" ]; then
  if [ ! -f "$DST" ]; then
    emit ERR "远端目标路径已存在且不是普通文件"
    exit 26
  fi
  if [ "$OVERWRITE" != "1" ]; then
    emit ERR "远端目标文件已存在（未指定允许覆盖）"
    exit 27
  fi
  EXISTS=1
  if STAT_OUT=$(stat -c '%d %i' -- "$DST" 2>/dev/null); then
    read -r TDEV TINO <<<"$STAT_OUT"
  elif STAT_OUT=$(stat -f '%d %i' -- "$DST" 2>/dev/null); then
    read -r TDEV TINO <<<"$STAT_OUT"
  fi
fi

umask 077
TMPDIR_PATH=$(mktemp -d "$PARENT/.wt-zmodem-${REQID}-XXXXXXXX") || { emit ERR "在目标父目录创建 0700 临时目录失败"; exit 28; }
chmod 0700 "$TMPDIR_PATH" || { rmdir "$TMPDIR_PATH" 2>/dev/null || true; emit ERR "设置临时目录 0700 权限失败"; exit 29; }
if STAT_OUT=$(stat -c '%d %i' -- "$TMPDIR_PATH" 2>/dev/null); then
  read -r DDEV DINO <<<"$STAT_OUT"
elif STAT_OUT=$(stat -f '%d %i' -- "$TMPDIR_PATH" 2>/dev/null); then
  read -r DDEV DINO <<<"$STAT_OUT"
else
  rmdir "$TMPDIR_PATH" 2>/dev/null || true
  emit ERR "无法读取远端临时目录设备与 inode"
  exit 29
fi

MID=""
if [ -r /etc/machine-id ]; then
  MID=$(head -n 1 /etc/machine-id 2>/dev/null | tr -cd 'a-zA-Z0-9_-')
fi
if [ -z "$MID" ]; then
  MID=$(hostname 2>/dev/null || uname -n 2>/dev/null || true)
fi

emit EXISTS "$EXISTS"
emit TDEV "$TDEV"
emit TINO "$TINO"
emit TMPDIR "$TMPDIR_PATH"
emit DDEV "$DDEV"
emit DINO "$DINO"
emit MID "$MID"
emit OK "1"
`

// RemotePreflightTarget 在远端检查 rz、校验与原子发布原语、权限、覆盖策略，并独占创建带请求 ID 前缀的 0700 临时目录。
func RemotePreflightTarget(ctx context.Context, sess RemoteSession, remotePath string, overwrite bool, tag, requestID string) (RemoteTargetPrep, error) {
	ow := "0"
	if overwrite {
		ow = "1"
	}
	reqToken := sanitizeReqToken(requestID)
	pattern := path.Join(path.Dir(remotePath), ".wt-zmodem-"+reqToken+"-*")
	pCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, code, sent, err := sess.RunRemoteCommand(pCtx, b64Cmd(remotePreflightTargetScript, tag, remotePath, ow, reqToken), true)
	kv := parseTaggedLines(out, tag)
	if err != nil {
		if sent {
			return RemoteTargetPrep{
				TargetPath:       remotePath,
				TempDirUncertain: true,
				TempDirPattern:   pattern,
			}, fmt.Errorf("远端目标预检回执丢失（命令已发出，临时目录可能已创建）: %w", err)
		}
		return RemoteTargetPrep{}, fmt.Errorf("远端目标预检未发出: %w", err)
	}
	if code != 0 || kv["OK"] != "1" {
		msg := kv["ERR"]
		if msg == "" {
			msg = fmt.Sprintf("远端目标预检失败（退出码 %d）", code)
		}
		if code == 0 && sent {
			return RemoteTargetPrep{
				TargetPath:       remotePath,
				TempDirUncertain: true,
				TempDirPattern:   pattern,
			}, errors.New(msg)
		}
		return RemoteTargetPrep{}, errors.New(msg)
	}
	tdev, _ := strconv.ParseUint(kv["TDEV"], 10, 64)
	tino, _ := strconv.ParseUint(kv["TINO"], 10, 64)
	ddev, errD := strconv.ParseUint(kv["DDEV"], 10, 64)
	dino, errI := strconv.ParseUint(kv["DINO"], 10, 64)
	tool := ParseToolVersion("rz", kv["VER"])
	tool.Path = kv["TOOL"]
	if kv["TMPDIR"] == "" || errD != nil || errI != nil || dino == 0 {
		return RemoteTargetPrep{
			TargetPath:       remotePath,
			TempDirUncertain: sent,
			TempDirPattern:   pattern,
		}, errors.New("远端目标预检未返回有效的临时目录身份")
	}
	return RemoteTargetPrep{
		TargetPath:     remotePath,
		TargetExists:   kv["EXISTS"] == "1",
		TargetDev:      tdev,
		TargetIno:      tino,
		TempDir:        kv["TMPDIR"],
		TempDirDev:     ddev,
		TempDirIno:     dino,
		TempDirPattern: pattern,
		Tool:           tool,
		HashTool:       kv["HASH_TOOL"],
		PublishPrim:    kv["PUB_PRIM"],
		MachineID:      kv["MID"],
	}, nil
}

func sanitizeReqToken(requestID string) string {
	var b strings.Builder
	for i := 0; i < len(requestID); i++ {
		c := requestID[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "req"
	}
	return b.String()
}

const remoteVerifyTempScript = `
set -u
TAG="$1"
TMPDIR_PATH="$2"
EXP_DDEV="$3"
EXP_DINO="$4"
EXPECT_NAME="$5"
HASH_TOOL="$6"
emit(){ printf '%s:%s=%s\n' "$TAG" "$1" "$2"; }

if [ ! -d "$TMPDIR_PATH" ] || [ -L "$TMPDIR_PATH" ]; then
  emit ERR "远端临时目录不存在或已被替换为符号链接"
  exit 30
fi
if STAT_OUT=$(stat -c '%d %i' -- "$TMPDIR_PATH" 2>/dev/null); then
  read -r CDDEV CDINO <<<"$STAT_OUT"
elif STAT_OUT=$(stat -f '%d %i' -- "$TMPDIR_PATH" 2>/dev/null); then
  read -r CDDEV CDINO <<<"$STAT_OUT"
else
  emit ERR "无法复核远端临时目录身份"
  exit 30
fi
if [ "$CDDEV" != "$EXP_DDEV" ] || [ "$CDINO" != "$EXP_DINO" ]; then
  emit ERR "远端临时目录身份不匹配（可能已被替换），拒绝校验"
  exit 30
fi

if command -v python3 >/dev/null 2>&1; then
  RES=$(python3 -c '
import os, sys, hashlib, stat as stmod
d, name = sys.argv[1], sys.argv[2]
entries = os.listdir(d)
if len(entries) != 1:
    print(f"ERR:临时目录包含 {len(entries)} 个条目，预期仅 1 个")
    sys.exit(31)
if entries[0] != name:
    print(f"ERR:收到意外文件名 {entries[0]!r}，预期 {name!r}")
    sys.exit(32)
p = os.path.join(d, name)
st = os.lstat(p)
if stmod.S_ISLNK(st.st_mode) or not stmod.S_ISREG(st.st_mode):
    print("ERR:接收条目不是普通文件或为符号链接")
    sys.exit(33)
h = hashlib.sha256()
with open(p, "rb") as f:
    while True:
        b = f.read(65536)
        if not b: break
        h.update(b)
print(f"OK:{st.st_dev} {st.st_ino} {st.st_size} {h.hexdigest()}")
' "$TMPDIR_PATH" "$EXPECT_NAME" 2>/dev/null)
  RC=$?
  if [ "$RC" -ne 0 ]; then
    emit ERR "${RES#ERR:}"
    exit "$RC"
  fi
  DATA="${RES#OK:}"
  read -r DEV INO SIZE SHA <<<"$DATA"
else
  shopt -s nullglob dotglob
  ITEMS=("$TMPDIR_PATH"/*)
  if [ "${#ITEMS[@]}" -ne 1 ]; then
    emit ERR "临时目录包含 ${#ITEMS[@]} 个条目，预期仅 1 个"
    exit 31
  fi
  FOUND_BASE=$(basename -- "${ITEMS[0]}")
  if [ "$FOUND_BASE" != "$EXPECT_NAME" ]; then
    emit ERR "收到意外文件名 $FOUND_BASE"
    exit 32
  fi
  P="${ITEMS[0]}"
  if [ -L "$P" ] || [ ! -f "$P" ]; then
    emit ERR "接收条目不是普通文件或为符号链接"
    exit 33
  fi
  if STAT_OUT=$(stat -c '%d %i %s' -- "$P" 2>/dev/null); then
    read -r DEV INO SIZE <<<"$STAT_OUT"
  elif STAT_OUT=$(stat -f '%d %i %z' -- "$P" 2>/dev/null); then
    read -r DEV INO SIZE <<<"$STAT_OUT"
  else
    emit ERR "无法读取接收文件元信息"
    exit 34
  fi
  case "$HASH_TOOL" in
    sha256sum) SHA=$(sha256sum -- "$P" 2>/dev/null | awk '{print $1}') ;;
    shasum) SHA=$(shasum -a 256 -- "$P" 2>/dev/null | awk '{print $1}') ;;
    openssl) SHA=$(openssl dgst -sha256 "$P" 2>/dev/null | awk '{print $NF}') ;;
    *) emit ERR "未知校验工具"; exit 35 ;;
  esac
fi

emit DEV "$DEV"
emit INO "$INO"
emit SIZE "$SIZE"
emit SHA "$SHA"
emit OK "1"
`

// RemoteVerifyTempFile 在远端复核临时目录 (dev, ino) 后独立回读检验单文件条目、属性、长度与 SHA-256。
func RemoteVerifyTempFile(ctx context.Context, sess RemoteSession, prep RemoteTargetPrep, expectedName string, expectedSize int64, expectedSHA256, tag string) (FileSnapshot, error) {
	vCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, code, _, err := sess.RunRemoteCommand(vCtx, b64Cmd(
		remoteVerifyTempScript,
		tag,
		prep.TempDir,
		strconv.FormatUint(prep.TempDirDev, 10),
		strconv.FormatUint(prep.TempDirIno, 10),
		expectedName,
		prep.HashTool,
	), true)
	kv := parseTaggedLines(out, tag)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("远端独立校验执行失败: %w", err)
	}
	if code != 0 || kv["OK"] != "1" {
		msg := kv["ERR"]
		if msg == "" {
			msg = fmt.Sprintf("远端独立校验失败（退出码 %d）", code)
		}
		return FileSnapshot{}, errors.New(msg)
	}
	dev, _ := strconv.ParseUint(kv["DEV"], 10, 64)
	ino, _ := strconv.ParseUint(kv["INO"], 10, 64)
	size, err := strconv.ParseInt(kv["SIZE"], 10, 64)
	if err != nil {
		return FileSnapshot{}, errors.New("远端校验返回非法文件长度")
	}
	sha := strings.ToLower(kv["SHA"])
	snap := FileSnapshot{
		Path:   path.Join(prep.TempDir, expectedName),
		Name:   expectedName,
		Dev:    dev,
		Ino:    ino,
		Size:   size,
		SHA256: sha,
	}
	if size != expectedSize {
		return snap, fmt.Errorf("远端接收文件长度不符: 期望 %d 字节，实际 %d 字节", expectedSize, size)
	}
	if sha != expectedSHA256 {
		return snap, fmt.Errorf("远端接收文件 SHA-256 不符: 期望 %s，实际 %s", expectedSHA256, sha)
	}
	return snap, nil
}

const remoteAtomicPublishScript = `
set -u
NONCE="$1"
TMPDIR_PATH="$2"
EXP_DDEV="$3"
EXP_DINO="$4"
TMPFILE="$5"
EXP_FDEV="$6"
EXP_FINO="$7"
EXP_FSIZE="$8"
EXP_FSHA="$9"
HASH_TOOL="${10}"
DST="${11}"
OVERWRITE="${12}"
PRIM="${13}"

# 发布前严格复核本次记录的临时目录和已校验临时文件 (dev, ino, size, SHA-256) 未变化。
if [ ! -d "$TMPDIR_PATH" ] || [ -L "$TMPDIR_PATH" ]; then
  printf '\036WT-PUB-ERR:%s:临时目录已被移除或替换为符号链接\037\n' "$NONCE"
  exit 40
fi
if [ -L "$TMPFILE" ] || [ ! -f "$TMPFILE" ]; then
  printf '\036WT-PUB-ERR:%s:已校验临时文件已被替换为非普通文件或符号链接\037\n' "$NONCE"
  exit 40
fi
if STAT_OUT=$(stat -c '%d %i' -- "$TMPDIR_PATH" 2>/dev/null); then
  read -r CDDEV CDINO <<<"$STAT_OUT"
elif STAT_OUT=$(stat -f '%d %i' -- "$TMPDIR_PATH" 2>/dev/null); then
  read -r CDDEV CDINO <<<"$STAT_OUT"
else
  printf '\036WT-PUB-ERR:%s:无法复核临时目录身份\037\n' "$NONCE"
  exit 40
fi
if [ "$CDDEV" != "$EXP_DDEV" ] || [ "$CDINO" != "$EXP_DINO" ]; then
  printf '\036WT-PUB-ERR:%s:临时目录身份已变化，拒绝发布\037\n' "$NONCE"
  exit 40
fi
if STAT_OUT=$(stat -c '%d %i %s' -- "$TMPFILE" 2>/dev/null); then
  read -r CFDEV CFINO CFSIZE <<<"$STAT_OUT"
elif STAT_OUT=$(stat -f '%d %i %z' -- "$TMPFILE" 2>/dev/null); then
  read -r CFDEV CFINO CFSIZE <<<"$STAT_OUT"
else
  printf '\036WT-PUB-ERR:%s:无法复核临时文件身份\037\n' "$NONCE"
  exit 40
fi
if [ "$CFDEV" != "$EXP_FDEV" ] || [ "$CFINO" != "$EXP_FINO" ] || [ "$CFSIZE" != "$EXP_FSIZE" ]; then
  printf '\036WT-PUB-ERR:%s:已校验临时文件身份或大小已变化，拒绝发布\037\n' "$NONCE"
  exit 40
fi
if [ -n "$EXP_FSHA" ]; then
  CUR_SHA=""
  if command -v python3 >/dev/null 2>&1; then
    CUR_SHA=$(python3 -c '
import hashlib, sys
h = hashlib.sha256()
with open(sys.argv[1], "rb") as f:
    while True:
        b = f.read(65536)
        if not b: break
        h.update(b)
print(h.hexdigest())
' "$TMPFILE" 2>/dev/null || true)
  else
    case "$HASH_TOOL" in
      sha256sum) CUR_SHA=$(sha256sum -- "$TMPFILE" 2>/dev/null | awk '{print $1}') ;;
      shasum) CUR_SHA=$(shasum -a 256 -- "$TMPFILE" 2>/dev/null | awk '{print $1}') ;;
      openssl) CUR_SHA=$(openssl dgst -sha256 "$TMPFILE" 2>/dev/null | awk '{print $NF}') ;;
    esac
  fi
  if [ "$CUR_SHA" != "$EXP_FSHA" ]; then
    printf '\036WT-PUB-ERR:%s:已校验临时文件内容摘要已变化，拒绝发布\037\n' "$NONCE"
    exit 40
  fi
fi

if [ "$PRIM" = "python3" ]; then
  MSG=$(python3 -c '
import os, stat, sys
tmp, dst, ow = sys.argv[1], sys.argv[2], sys.argv[3] == "1"
if not ow:
    try:
        os.link(tmp, dst)
    except FileExistsError:
        print("EXISTS")
        sys.exit(41)
    except OSError as e:
        print(f"ERR:{e}")
        sys.exit(42)
    print("OK")
else:
    try:
        st = os.lstat(dst)
        if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
            print("ERR:目标路径为目录、符号链接或特殊文件，拒绝覆盖")
            sys.exit(43)
    except FileNotFoundError:
        pass
    try:
        os.replace(tmp, dst)
    except OSError as e:
        print(f"ERR:{e}")
        sys.exit(44)
    print("OK")
' "$TMPFILE" "$DST" "$OVERWRITE" 2>&1)
  RC=$?
  if [ "$RC" -eq 0 ] && [ "$MSG" = "OK" ]; then
    printf '\036WT-PUB-OK:%s\037\n' "$NONCE"
    exit 0
  elif [ "$RC" -eq 41 ] || [ "$MSG" = "EXISTS" ]; then
    printf '\036WT-PUB-EXISTS:%s\037\n' "$NONCE"
    exit 41
  else
    printf '\036WT-PUB-ERR:%s:%s\037\n' "$NONCE" "${MSG#ERR:}"
    exit 42
  fi
fi

if [ "$OVERWRITE" != "1" ]; then
  if [ -e "$DST" ] || [ -L "$DST" ]; then
    printf '\036WT-PUB-EXISTS:%s\037\n' "$NONCE"
    exit 41
  fi
  if ERR_MSG=$(ln -T -- "$TMPFILE" "$DST" 2>&1); then
    printf '\036WT-PUB-OK:%s\037\n' "$NONCE"
    exit 0
  fi
  if [ -e "$DST" ] || [ -L "$DST" ]; then
    printf '\036WT-PUB-EXISTS:%s\037\n' "$NONCE"
    exit 41
  fi
  printf '\036WT-PUB-ERR:%s:%s\037\n' "$NONCE" "$ERR_MSG"
  exit 42
else
  if [ -L "$DST" ] || [ -d "$DST" ]; then
    printf '\036WT-PUB-ERR:%s:目标路径为目录或符号链接，拒绝覆盖\037\n' "$NONCE"
    exit 43
  fi
  if ERR_MSG=$(mv -T -- "$TMPFILE" "$DST" 2>&1); then
    printf '\036WT-PUB-OK:%s\037\n' "$NONCE"
    exit 0
  fi
  printf '\036WT-PUB-ERR:%s:%s\037\n' "$NONCE" "$ERR_MSG"
  exit 44
fi
`

// RemoteAtomicPublish 执行远端原子发布；区分未发出（not_published）与已发出后丢失回执（unknown）。
func RemoteAtomicPublish(ctx context.Context, sess RemoteSession, prep RemoteTargetPrep, verified FileSnapshot, targetPath string, overwrite bool, nonce string) (string, error) {
	if err := ctx.Err(); err != nil {
		return control.PublishNotPublished, fmt.Errorf("发布前请求已取消: %w", err)
	}
	if err := sess.CheckBound(); err != nil {
		return control.PublishNotPublished, fmt.Errorf("发布前复核目标绑定失败: %w", err)
	}
	ow := "0"
	if overwrite {
		ow = "1"
	}
	pubCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, code, sent, err := sess.RunRemoteCommand(pubCtx, b64Cmd(
		remoteAtomicPublishScript,
		nonce,
		prep.TempDir,
		strconv.FormatUint(prep.TempDirDev, 10),
		strconv.FormatUint(prep.TempDirIno, 10),
		verified.Path,
		strconv.FormatUint(verified.Dev, 10),
		strconv.FormatUint(verified.Ino, 10),
		strconv.FormatInt(verified.Size, 10),
		verified.SHA256,
		prep.HashTool,
		targetPath,
		ow,
		prep.PublishPrim,
	), true)
	okMark := []byte("\x1eWT-PUB-OK:" + nonce + "\x1f")
	existsMark := []byte("\x1eWT-PUB-EXISTS:" + nonce + "\x1f")
	errPrefix := []byte("\x1eWT-PUB-ERR:" + nonce + ":")

	if bytes.Contains(out, okMark) && err == nil && code == 0 {
		return control.PublishPublished, nil
	}
	if bytes.Contains(out, existsMark) {
		return control.PublishNotPublished, fmt.Errorf("远端目标文件已存在（可能被其他进程并发创建），已保留原文件: %s", targetPath)
	}
	if idx := bytes.Index(out, errPrefix); idx >= 0 {
		rest := out[idx+len(errPrefix):]
		if end := bytes.IndexByte(rest, 0x1f); end >= 0 {
			rest = rest[:end]
		}
		return control.PublishNotPublished, fmt.Errorf("远端发布失败: %s", strings.TrimSpace(string(rest)))
	}
	if err != nil {
		if !sent {
			return control.PublishNotPublished, fmt.Errorf("发布命令尚未发送到远端: %w", err)
		}
		return control.PublishUnknown, fmt.Errorf("发布请求发出后未收到可信回执，结果未知: %w", err)
	}
	return control.PublishUnknown, fmt.Errorf("发布命令退出（退出码 %d）但缺少匹配回执，结果未知", code)
}

const remoteCleanupTempScript = `
set -u
TAG="$1"
TMPDIR_PATH="$2"
EXP_DDEV="$3"
EXP_DINO="$4"
TMPFILE="$5"
EXP_FDEV="$6"
EXP_FINO="$7"
emit(){ printf '%s:%s=%s\n' "$TAG" "$1" "$2"; }

if [ ! -e "$TMPDIR_PATH" ] && [ ! -L "$TMPDIR_PATH" ]; then
  emit OK "1"
  exit 0
fi
if [ -L "$TMPDIR_PATH" ] || [ ! -d "$TMPDIR_PATH" ]; then
  emit ERR "远端临时目录已被替换为符号链接或非目录，已保留未删除"
  exit 50
fi
if STAT_OUT=$(stat -c '%d %i' -- "$TMPDIR_PATH" 2>/dev/null); then
  read -r CDDEV CDINO <<<"$STAT_OUT"
elif STAT_OUT=$(stat -f '%d %i' -- "$TMPDIR_PATH" 2>/dev/null); then
  read -r CDDEV CDINO <<<"$STAT_OUT"
else
  emit ERR "无法复核远端临时目录身份，已保留未删除"
  exit 50
fi
if [ "$CDDEV" != "$EXP_DDEV" ] || [ "$CDINO" != "$EXP_DINO" ]; then
  emit ERR "远端临时目录身份不匹配（可能已被替换），已保留未删除"
  exit 50
fi

if [ -n "$TMPFILE" ] && { [ -e "$TMPFILE" ] || [ -L "$TMPFILE" ]; }; then
  if [ -L "$TMPFILE" ] || [ ! -f "$TMPFILE" ]; then
    emit ERR "临时路径不是普通文件，已保留未删除"
    exit 52
  fi
  if [ "$EXP_FINO" != "0" ]; then
    if STAT_OUT=$(stat -c '%d %i' -- "$TMPFILE" 2>/dev/null); then
      read -r CDEV CINO <<<"$STAT_OUT"
    elif STAT_OUT=$(stat -f '%d %i' -- "$TMPFILE" 2>/dev/null); then
      read -r CDEV CINO <<<"$STAT_OUT"
    else
      CDEV=""; CINO=""
    fi
    if [ "$CDEV" != "$EXP_FDEV" ] || [ "$CINO" != "$EXP_FINO" ]; then
      emit ERR "临时文件身份不匹配，已保留未删除"
      exit 51
    fi
  fi
  rm -f -- "$TMPFILE" 2>/dev/null || { emit ERR "删除远端临时文件失败"; exit 53; }
fi

rmdir -- "$TMPDIR_PATH" 2>/dev/null || { emit ERR "删除远端空临时目录失败（可能仍有残留条目或权限不足）"; exit 54; }
emit OK "1"
`

// RemoteCleanupTemp 先按 (TempDirDev, TempDirIno) 复核目录身份，再定向删除本次临时条目并 rmdir。
func RemoteCleanupTemp(ctx context.Context, sess RemoteSession, requestID string, prep RemoteTargetPrep, tempSnap *FileSnapshot, fallbackName, tag string) control.TransferCleanup {
	if prep.TempDir == "" {
		return control.TransferCleanup{Status: control.CleanupNotNeeded, RequestID: requestID}
	}
	endpoint := "remote_attach:" + sess.SessionID()
	failCleanup := func(status, msg string) control.TransferCleanup {
		return control.TransferCleanup{
			Status:          status,
			Endpoint:        endpoint,
			TempPath:        prep.TempDir,
			RequestID:       requestID,
			Message:         msg,
			SuggestedAction: fmt.Sprintf("请仅在会话 %s 核查并移除本次请求 (%s) 残留的临时目录 %s，勿删除最终目标文件", sess.SessionID(), requestID, prep.TempDir),
		}
	}
	if sess.TakenOver() {
		return failCleanup(control.CleanupFailed, "会话已由人工接管，未自动发送清理命令")
	}
	if err := sess.CheckBound(); err != nil {
		return failCleanup(control.CleanupUnknown, fmt.Sprintf("失去目标会话绑定，无法确认清理结果: %v", err))
	}
	if !sess.IsRemoteReady() {
		return failCleanup(control.CleanupUnknown, "远端提示符未确认就绪，未发送清理命令")
	}

	tmpFile := ""
	expDev := "0"
	expIno := "0"
	if tempSnap != nil && tempSnap.Path != "" {
		tmpFile = tempSnap.Path
		expDev = strconv.FormatUint(tempSnap.Dev, 10)
		expIno = strconv.FormatUint(tempSnap.Ino, 10)
	} else if fallbackName != "" {
		tmpFile = path.Join(prep.TempDir, fallbackName)
	}

	cCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, code, _, err := sess.RunRemoteCommand(cCtx, b64Cmd(
		remoteCleanupTempScript,
		tag,
		prep.TempDir,
		strconv.FormatUint(prep.TempDirDev, 10),
		strconv.FormatUint(prep.TempDirIno, 10),
		tmpFile,
		expDev,
		expIno,
	), true)
	kv := parseTaggedLines(out, tag)
	if err != nil {
		return failCleanup(control.CleanupUnknown, fmt.Sprintf("远端清理回执丢失: %v", err))
	}
	if code != 0 || kv["OK"] != "1" {
		msg := kv["ERR"]
		if msg == "" {
			msg = fmt.Sprintf("远端清理失败（退出码 %d）", code)
		}
		return failCleanup(control.CleanupFailed, msg)
	}
	return control.TransferCleanup{Status: control.CleanupCleaned, Endpoint: endpoint, RequestID: requestID}
}

// remoteToolWrapperScript 在子 Shell 内保护并保证还原终端模式（含 EXIT/INT/TERM/HUP），限制接收端空闲等待并按随机标记切换字节流。
const remoteToolWrapperScript = `
NONCE="$1"
MODE="$2"
TOOL="$3"
ARG="$4"
(
  if [ "$MODE" = "rz" ]; then
    cd -- "$ARG" || exit 61
  fi
  SAVED_STTY=$(stty -g 2>/dev/null || true)
  __wt_zm_done=0
  __wt_zm_exit() {
    local rc=$?
    if [ "$__wt_zm_done" = "1" ]; then return "$rc"; fi
    __wt_zm_done=1
    if [ -n "$SAVED_STTY" ]; then
      stty "$SAVED_STTY" 2>/dev/null || stty sane 2>/dev/null || true
    else
      stty sane 2>/dev/null || true
    fi
    printf '\036WT-ZM-END:%s:%s\037' "$NONCE" "$rc"
    return "$rc"
  }
  trap __wt_zm_exit EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  stty raw -echo -ixon -ixoff -icrnl -onlcr 2>/dev/null || stty -echo -icrnl -onlcr 2>/dev/null || true
  printf '\036WT-ZM-BEGIN:%s\037' "$NONCE"
  if [ "$MODE" = "rz" ]; then
    "$TOOL" -b -e -q -R -t 100 2>/dev/null
  else
    # 让 sz 的 stdout 经管道输出到 cat，避免部分平台 lrzsz 退出前还原终端模式时冲掉 PTY 缓冲里的末尾 "OO"。
    if command -v cat >/dev/null 2>&1; then
      "$TOOL" -b -e -q -- "$ARG" 2>/dev/null | cat
      exit "${PIPESTATUS[0]}"
    else
      "$TOOL" -b -e -q -- "$ARG" 2>/dev/null
    fi
  fi
)
`

// BuildRemoteToolCommand 生成在远端受控子 Shell 中启动 sz 或 rz 的命令。
func BuildRemoteToolCommand(nonce, mode, toolPath, arg string) string {
	return b64Cmd(remoteToolWrapperScript, nonce, mode, toolPath, arg)
}
