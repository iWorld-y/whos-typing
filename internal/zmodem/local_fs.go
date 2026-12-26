// 本文件实现本地端点的预检、源文件稳定性快照、0700 临时目录、独立回读校验、原子发布与定向清理。
package zmodem

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"whos-typing/internal/control"
)

// FileSnapshot 记录普通文件的身份与完整性快照，用于源稳定性核对与同文件识别。
type FileSnapshot struct {
	Path      string
	Name      string
	Dev       uint64
	Ino       uint64
	Size      int64
	MtimeSec  int64
	MtimeNSec int64
	SHA256    string
	MachineID string
}

// LocalTargetPrep 保存本地下载预检后的目标与独占临时目录信息。
type LocalTargetPrep struct {
	TargetPath   string
	TargetExists bool
	TargetDev    uint64
	TargetIno    uint64
	TempDir      string
	TempDirDev   uint64
	TempDirIno   uint64
	Tool         ToolInfo
	MachineID    string
}

func localMachineID() string {
	host, _ := os.Hostname()
	return host
}

// PreflightLocalSource 校验本地源文件为可读普通文件（拒绝链接、目录和特殊文件），记录快照并计算 SHA-256。
func PreflightLocalSource(path string) (FileSnapshot, error) {
	return preflightLocalSourceCtx(context.Background(), path)
}

func preflightLocalSourceCtx(ctx context.Context, path string) (FileSnapshot, error) {
	if err := control.ValidateLocalPath(path); err != nil {
		return FileSnapshot{}, err
	}
	linfo, err := os.Lstat(path)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("无法读取本地源文件: %w", err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return FileSnapshot{}, fmt.Errorf("拒绝符号链接作为源文件: %s", path)
	}
	if !linfo.Mode().IsRegular() {
		return FileSnapshot{}, fmt.Errorf("本地源路径不是普通文件: %s", path)
	}
	f, err := openNoFollowReadOnly(path)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("打开本地源文件失败: %w", err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("读取本地源文件状态失败: %w", err)
	}
	if !finfo.Mode().IsRegular() {
		return FileSnapshot{}, fmt.Errorf("本地源路径不是普通文件: %s", path)
	}
	stat, ok := finfo.Sys().(*syscall.Stat_t)
	if !ok {
		return FileSnapshot{}, errors.New("无法读取本地文件设备与 inode 信息")
	}

	n, sum, err := hashReaderCtx(ctx, f)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("计算本地源文件 SHA-256 失败: %w", err)
	}
	if n != finfo.Size() {
		return FileSnapshot{}, fmt.Errorf("读取本地源文件期间长度变化: 期望 %d 实际 %d", finfo.Size(), n)
	}
	mt := finfo.ModTime()
	return FileSnapshot{
		Path:      path,
		Name:      filepath.Base(path),
		Dev:       uint64(stat.Dev),
		Ino:       uint64(stat.Ino),
		Size:      n,
		MtimeSec:  mt.Unix(),
		MtimeNSec: int64(mt.Nanosecond()),
		SHA256:    sum,
		MachineID: localMachineID(),
	}, nil
}

func hashReaderCtx(ctx context.Context, r io.Reader) (int64, string, error) {
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var total int64
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return total, "", err
			}
		}
		n, err := r.Read(buf)
		if n > 0 {
			total += int64(n)
			_, _ = h.Write(buf[:n])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, hex.EncodeToString(h.Sum(nil)), nil
			}
			return total, "", err
		}
	}
}

// RecheckLocalSource 复核本地源文件在传输期间未发生替换或内容变化。
func RecheckLocalSource(initial FileSnapshot) error {
	now, err := PreflightLocalSource(initial.Path)
	if err != nil {
		return fmt.Errorf("源文件复核失败: %w", err)
	}
	if now.Dev != initial.Dev || now.Ino != initial.Ino || now.Size != initial.Size ||
		now.MtimeSec != initial.MtimeSec || now.MtimeNSec != initial.MtimeNSec || now.SHA256 != initial.SHA256 {
		return errors.New("本地源文件在传输期间发生变化，已中止发布")
	}
	return nil
}

// PreflightLocalTarget 校验本地目标路径和父目录权限，并独占创建 0700 私有临时子目录。
func PreflightLocalTarget(targetPath string, overwrite bool, tool ToolInfo) (LocalTargetPrep, error) {
	if err := control.ValidateLocalPath(targetPath); err != nil {
		return LocalTargetPrep{}, err
	}
	parent := filepath.Dir(targetPath)
	pinfo, err := os.Stat(parent)
	if err != nil {
		return LocalTargetPrep{}, fmt.Errorf("本地目标父目录不可访问: %w", err)
	}
	if !pinfo.IsDir() {
		return LocalTargetPrep{}, fmt.Errorf("本地目标父路径不是目录: %s", parent)
	}

	prep := LocalTargetPrep{
		TargetPath: targetPath,
		Tool:       tool,
		MachineID:  localMachineID(),
	}
	if info, err := os.Lstat(targetPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return LocalTargetPrep{}, fmt.Errorf("拒绝符号链接作为目标路径: %s", targetPath)
		}
		if !info.Mode().IsRegular() {
			return LocalTargetPrep{}, fmt.Errorf("目标路径已存在且不是普通文件: %s", targetPath)
		}
		if !overwrite {
			return LocalTargetPrep{}, fmt.Errorf("目标文件已存在（未指定允许覆盖）: %s", targetPath)
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			prep.TargetExists = true
			prep.TargetDev = uint64(stat.Dev)
			prep.TargetIno = uint64(stat.Ino)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return LocalTargetPrep{}, fmt.Errorf("检查本地目标路径失败: %w", err)
	}

	tmpDir, err := os.MkdirTemp(parent, ".wt-zmodem-*")
	if err != nil {
		return LocalTargetPrep{}, fmt.Errorf("在本地目标目录创建私有临时目录失败: %w", err)
	}
	if err := os.Chmod(tmpDir, 0700); err != nil {
		_ = os.Remove(tmpDir)
		return LocalTargetPrep{}, fmt.Errorf("设置私有临时目录权限失败: %w", err)
	}
	dinfo, err := os.Lstat(tmpDir)
	if err != nil {
		_ = os.Remove(tmpDir)
		return LocalTargetPrep{}, fmt.Errorf("校验私有临时目录失败: %w", err)
	}
	dstat, ok := dinfo.Sys().(*syscall.Stat_t)
	if !ok || !dinfo.IsDir() || dinfo.Mode().Perm() != 0700 || int(dstat.Uid) != os.Geteuid() {
		_ = os.Remove(tmpDir)
		return LocalTargetPrep{}, errors.New("私有临时目录所有者或权限不符合 0700 要求")
	}
	prep.TempDir = tmpDir
	prep.TempDirDev = uint64(dstat.Dev)
	prep.TempDirIno = uint64(dstat.Ino)
	return prep, nil
}

// PreflightLocalTargetDir 校验本地接收文件夹为可访问非链接目录，并在其中独占创建 0700 私有临时子目录（用于免接入下载）。
func PreflightLocalTargetDir(destDir string, tool ToolInfo) (LocalTargetPrep, error) {
	if destDir == "" {
		return LocalTargetPrep{}, errors.New("本地接收文件夹路径不能为空")
	}
	for i := 0; i < len(destDir); i++ {
		if destDir[i] == 0 || destDir[i] < 0x20 || destDir[i] == 0x7f {
			return LocalTargetPrep{}, errors.New("本地接收文件夹路径包含非法控制字符")
		}
	}
	linfo, err := os.Lstat(destDir)
	if err != nil {
		return LocalTargetPrep{}, fmt.Errorf("本地接收文件夹不可访问: %w", err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
		return LocalTargetPrep{}, fmt.Errorf("本地接收路径不是有效文件夹或为符号链接: %s", destDir)
	}

	tmpDir, err := os.MkdirTemp(destDir, ".wt-zmodem-*")
	if err != nil {
		return LocalTargetPrep{}, fmt.Errorf("在本地接收文件夹创建私有临时目录失败: %w", err)
	}
	if err := os.Chmod(tmpDir, 0700); err != nil {
		_ = os.Remove(tmpDir)
		return LocalTargetPrep{}, fmt.Errorf("设置私有临时目录权限失败: %w", err)
	}
	dinfo, err := os.Lstat(tmpDir)
	if err != nil {
		_ = os.Remove(tmpDir)
		return LocalTargetPrep{}, fmt.Errorf("校验私有临时目录失败: %w", err)
	}
	dstat, ok := dinfo.Sys().(*syscall.Stat_t)
	if !ok || !dinfo.IsDir() || dinfo.Mode().Perm() != 0700 || int(dstat.Uid) != os.Geteuid() {
		_ = os.Remove(tmpDir)
		return LocalTargetPrep{}, errors.New("私有临时目录所有者或权限不符合 0700 要求")
	}
	return LocalTargetPrep{
		TempDir:    tmpDir,
		TempDirDev: uint64(dstat.Dev),
		TempDirIno: uint64(dstat.Ino),
		Tool:       tool,
		MachineID:  localMachineID(),
	}, nil
}

// verifyLocalTempDirIdentity 复核本次记录的 0700 临时目录未被移走或替换为其他目录/链接。
func verifyLocalTempDirIdentity(prep LocalTargetPrep) error {
	if prep.TempDir == "" {
		return errors.New("临时目录路径为空")
	}
	info, err := os.Lstat(prep.TempDir)
	if err != nil {
		return fmt.Errorf("检查本地临时目录失败: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("本地临时目录已被替换为符号链接或非目录")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(stat.Dev) != prep.TempDirDev || uint64(stat.Ino) != prep.TempDirIno || int(stat.Uid) != os.Geteuid() || info.Mode().Perm() != 0700 {
		return errors.New("本地临时目录身份或权限已变化（可能已被替换）")
	}
	return nil
}

// VerifyLocalTempFile 独立回读本次记录的 0700 临时目录，校验仅含预期的单个普通文件且长度和 SHA-256 完全匹配。
func VerifyLocalTempFile(prep LocalTargetPrep, expectedName string, expectedSize int64, expectedSHA256 string) (FileSnapshot, error) {
	return verifyLocalTempFileCtx(context.Background(), prep, expectedName, expectedSize, expectedSHA256)
}

func verifyLocalTempFileCtx(ctx context.Context, prep LocalTargetPrep, expectedName string, expectedSize int64, expectedSHA256 string) (FileSnapshot, error) {
	if err := verifyLocalTempDirIdentity(prep); err != nil {
		return FileSnapshot{}, err
	}
	entries, err := os.ReadDir(prep.TempDir)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("读取本地临时目录失败: %w", err)
	}
	if len(entries) != 1 {
		return FileSnapshot{}, fmt.Errorf("临时目录包含 %d 个条目，预期仅 1 个文件", len(entries))
	}
	if entries[0].Name() != expectedName {
		return FileSnapshot{}, fmt.Errorf("临时目录中收到意外文件名 %q，预期 %q", entries[0].Name(), expectedName)
	}
	fullPath := filepath.Join(prep.TempDir, expectedName)
	snap, err := preflightLocalSourceCtx(ctx, fullPath)
	if err != nil {
		return FileSnapshot{}, fmt.Errorf("校验本地接收临时文件失败: %w", err)
	}
	if snap.Size != expectedSize {
		return snap, fmt.Errorf("接收文件长度不符: 期望 %d 字节，实际 %d 字节", expectedSize, snap.Size)
	}
	if snap.SHA256 != expectedSHA256 {
		return snap, fmt.Errorf("接收文件 SHA-256 不符: 期望 %s，实际 %s", expectedSHA256, snap.SHA256)
	}
	return snap, nil
}

func recheckLocalTempFileFull(ctx context.Context, prep LocalTargetPrep, verified FileSnapshot) error {
	if err := verifyLocalTempDirIdentity(prep); err != nil {
		return fmt.Errorf("发布前复核临时目录失败: %w", err)
	}
	vinfo, err := os.Lstat(verified.Path)
	if err != nil {
		return fmt.Errorf("发布前复核临时文件失败: %w", err)
	}
	if vinfo.Mode()&os.ModeSymlink != 0 || !vinfo.Mode().IsRegular() {
		return errors.New("已校验临时文件已被替换为非普通文件或符号链接，拒绝发布")
	}
	f, err := openNoFollowReadOnly(verified.Path)
	if err != nil {
		return fmt.Errorf("发布前打开临时文件复核失败: %w", err)
	}
	finfo, fstatErr := f.Stat()
	var actualSHA string
	var readBytes int64
	var hashErr error
	if fstatErr == nil {
		readBytes, actualSHA, hashErr = hashReaderCtx(ctx, f)
	}
	_ = f.Close()
	if fstatErr != nil || hashErr != nil {
		if hashErr != nil && ctx != nil && ctx.Err() != nil {
			return hashErr
		}
		return fmt.Errorf("发布前复核临时文件摘要失败: %v %v", fstatErr, hashErr)
	}
	vstat, ok := finfo.Sys().(*syscall.Stat_t)
	if !ok || !finfo.Mode().IsRegular() || uint64(vstat.Dev) != verified.Dev || uint64(vstat.Ino) != verified.Ino ||
		readBytes != verified.Size || finfo.Size() != verified.Size || (verified.SHA256 != "" && actualSHA != verified.SHA256) {
		return errors.New("已校验临时文件身份或内容摘要已变化，拒绝发布")
	}
	return nil
}

// PublishLocalAtomic 在复核临时目录及已校验文件 (dev, ino, size, SHA-256) 身份与完整摘要无误后，原子发布到最终路径。
func PublishLocalAtomic(prep LocalTargetPrep, verified FileSnapshot, targetPath string, overwrite bool) (publishStatus string, err error) {
	return PublishLocalAtomicWithCheck(context.Background(), prep, verified, targetPath, overwrite, true, nil)
}

// PublishLocalAtomicWithCheck 将可选全文件回读复核放在最终 ctx/绑定检查之前，避免耗时回读期间取消或接管仍覆盖目标，
// 并在真正落盘前轻量复核上下文、临时目录与文件 (dev, ino, size, mtime) 身份。
func PublishLocalAtomicWithCheck(ctx context.Context, prep LocalTargetPrep, verified FileSnapshot, targetPath string, overwrite bool, verifyFullHash bool, finalCheck func() error) (publishStatus string, err error) {
	if verifyFullHash {
		if err := recheckLocalTempFileFull(ctx, prep, verified); err != nil {
			return control.PublishNotPublished, err
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return control.PublishNotPublished, err
		}
	}
	if finalCheck != nil {
		if err := finalCheck(); err != nil {
			return control.PublishNotPublished, err
		}
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return control.PublishNotPublished, err
		}
	}
	if err := verifyLocalTempDirIdentity(prep); err != nil {
		return control.PublishNotPublished, fmt.Errorf("发布前复核临时目录失败: %w", err)
	}
	vinfo, err := os.Lstat(verified.Path)
	if err != nil {
		return control.PublishNotPublished, fmt.Errorf("发布前复核临时文件失败: %w", err)
	}
	vstat, ok := vinfo.Sys().(*syscall.Stat_t)
	if !ok || vinfo.Mode()&os.ModeSymlink != 0 || !vinfo.Mode().IsRegular() ||
		uint64(vstat.Dev) != verified.Dev || uint64(vstat.Ino) != verified.Ino || vinfo.Size() != verified.Size {
		return control.PublishNotPublished, errors.New("已校验临时文件身份或长度已变化，拒绝发布")
	}
	if !verifyFullHash && (verified.MtimeSec != 0 || verified.MtimeNSec != 0) {
		mt := vinfo.ModTime()
		if mt.Unix() != verified.MtimeSec || int64(mt.Nanosecond()) != verified.MtimeNSec {
			return control.PublishNotPublished, errors.New("已校验临时文件修改时间已变化，拒绝发布")
		}
	}

	if !overwrite {
		if err := os.Link(verified.Path, targetPath); err != nil {
			if errors.Is(err, os.ErrExist) {
				return control.PublishNotPublished, fmt.Errorf("目标文件已存在（可能被并发创建），已保留原文件: %s", targetPath)
			}
			return control.PublishNotPublished, fmt.Errorf("创建目标硬链接失败: %w", err)
		}
		return control.PublishPublished, nil
	}
	if info, statErr := os.Lstat(targetPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return control.PublishNotPublished, fmt.Errorf("目标路径不是普通文件（目录或符号链接），拒绝覆盖: %s", targetPath)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return control.PublishNotPublished, fmt.Errorf("发布前复核目标失败: %w", statErr)
	}
	if err := os.Rename(verified.Path, targetPath); err != nil {
		return control.PublishNotPublished, fmt.Errorf("原子替换目标文件失败: %w", err)
	}
	return control.PublishPublished, nil
}

// CleanupLocalTemp 先按 (dev, ino) 复核临时目录身份，再定向清理本次记录的临时文件与空目录；身份不符时绝不删除并报告。
func CleanupLocalTemp(requestID string, prep LocalTargetPrep, tempSnap *FileSnapshot, expectedName string) control.TransferCleanup {
	if prep.TempDir == "" {
		return control.TransferCleanup{Status: control.CleanupNotNeeded, RequestID: requestID}
	}
	fail := func(msg string) control.TransferCleanup {
		return control.TransferCleanup{
			Status:          control.CleanupFailed,
			Endpoint:        "local",
			TempPath:        prep.TempDir,
			RequestID:       requestID,
			Message:         msg,
			SuggestedAction: fmt.Sprintf("请仅核查并手工清理本次请求 (%s) 的临时路径 %s，切勿删除最终目标文件", requestID, prep.TempDir),
		}
	}
	if _, err := os.Lstat(prep.TempDir); errors.Is(err, os.ErrNotExist) {
		return control.TransferCleanup{Status: control.CleanupCleaned, Endpoint: "local", RequestID: requestID}
	}
	// 严格复核临时目录本身的 dev/ino/perm/uid，若被移走并替换成其他目录或符号链接，绝不删其中的任何文件！
	if err := verifyLocalTempDirIdentity(prep); err != nil {
		return fail(fmt.Sprintf("%v，已保留未删除", err))
	}

	var errs []string
	if tempSnap != nil && tempSnap.Path != "" {
		if info, err := os.Lstat(tempSnap.Path); err == nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() ||
				(tempSnap.Ino != 0 && (uint64(stat.Dev) != tempSnap.Dev || uint64(stat.Ino) != tempSnap.Ino)) {
				errs = append(errs, "临时文件身份不匹配，已保留未删除")
			} else if rmErr := os.Remove(tempSnap.Path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				errs = append(errs, fmt.Sprintf("删除临时文件失败: %v", rmErr))
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Sprintf("检查临时文件失败: %v", err))
		}
	} else if expectedName != "" {
		// 仅在已通过 (TempDirDev, TempDirIno) 身份验证的私有 0700 目录中清理预期名称的未完成普通文件。
		candidate := filepath.Join(prep.TempDir, expectedName)
		if info, err := os.Lstat(candidate); err == nil {
			stat, ok := info.Sys().(*syscall.Stat_t)
			if ok && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && int(stat.Uid) == os.Geteuid() {
				if rmErr := os.Remove(candidate); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					errs = append(errs, fmt.Sprintf("删除未完成临时文件失败: %v", rmErr))
				}
			} else {
				errs = append(errs, "临时目录中预期文件名条目属性异常，已保留未删除")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Sprintf("检查未完成临时文件失败: %v", err))
		}
	}

	if len(errs) == 0 {
		if rmDirErr := os.Remove(prep.TempDir); rmDirErr != nil && !errors.Is(rmDirErr, os.ErrNotExist) {
			errs = append(errs, fmt.Sprintf("删除临时目录失败: %v", rmDirErr))
		}
	}
	if len(errs) > 0 {
		return fail(strings.Join(errs, "；"))
	}
	return control.TransferCleanup{Status: control.CleanupCleaned, Endpoint: "local", RequestID: requestID}
}

func openNoFollowReadOnly(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

// sameFileConflict 判断两端是否可能指向同一主机上的同一文件。
func sameFileConflict(srcSnap FileSnapshot, srcHost string, dstPath string, dstExists bool, dstDev, dstIno uint64, dstMachine, dstHost string) bool {
	sameHost := (srcSnap.MachineID != "" && dstMachine != "" && srcSnap.MachineID == dstMachine) ||
		(srcHost != "" && dstHost != "" && strings.EqualFold(srcHost, dstHost))
	if !sameHost {
		return false
	}
	if dstExists && srcSnap.Dev == dstDev && srcSnap.Ino == dstIno && srcSnap.Ino != 0 {
		return true
	}
	return srcSnap.Path == dstPath
}
