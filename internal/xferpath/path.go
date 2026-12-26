// Package xferpath 把一条路径归到「磁盘上的那一个」。
//
// 同一个文件有好几种写法:大小写不同(Windows 的文件名不分大小写)、斜杠方向不同、绕一层 ..、带长路径前缀、
// 经由指向同一目录的符号链接或目录联接。文件传输两头都要把它们认成同一个:Agent 的路径占用按 Key 算键
// (同一条路径上的第二次上传要被拒,2026-12-26),CLI 的下载锁按 Canonical 定位锁文件(同一个本地文件同时只许
// 一个下载在写,2026-12-26)。
package xferpath

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Canonical 解析后的真实位置,保留磁盘上的大小写。
//   - 符号链接:解析到真实位置。目标还不存在就解析它所在的目录、目录里的名字照抄——目标这会儿多半还不存在;
//     目标自己是个符号链接时,「在」和「不在」解析出来的不是同一个,要同一个键的调用方在占的那一刻算一次记下来;
//   - Windows 的目录联接:它不算符号链接,filepath.EvalSymlinks 不跟它,另外解析(pastJunctions);
//   - 斜杠方向、多余的点和 ..:filepath.Abs / filepath.Clean 已经归一;长路径前缀 \\?\ 去掉。
//
// 解析不了(目录也不在了)就按绝对路径算。8.3 短名、映射盘符和它背后的 UNC 路径这些不处理。
// 会做几次 stat,别在锁里调。
func Canonical(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		dir, base := filepath.Split(abs)
		if rd, derr := filepath.EvalSymlinks(filepath.Clean(dir)); derr == nil {
			real = filepath.Join(rd, base)
		} else {
			real = abs
		}
	}
	if runtime.GOOS == "windows" {
		real = pastJunctions(real)
	}
	return strings.TrimPrefix(real, `\\?\`)
}

// pastJunctions Windows 的目录联接(mount point)是「名字替代」的重解析点,却不算符号链接:filepath.EvalSymlinks 不跟它,
// 经由它的路径(下面的文件已经在也一样)反而整条解析不了。os.Readlink 读得出它的目标。从里往外找祖先里的联接,
// 换成它的目标再解析一遍(目标里可能还有符号链接或联接;文件还不存在就只解析目录那部分)。
// 换过之后回到开头再找:最多 32 次,联接互相指成环时到顶就停。
func pastJunctions(path string) string {
	for hops := 0; hops < 32; hops++ {
		next, found := swapJunction(path)
		if !found {
			return path
		}
		if real, err := filepath.EvalSymlinks(next); err == nil {
			path = real
		} else if rd, derr := filepath.EvalSymlinks(filepath.Dir(next)); derr == nil {
			path = filepath.Join(rd, filepath.Base(next))
		} else {
			path = next
		}
	}
	return path
}

// swapJunction 从里往外找第一个读得出目标的祖先目录(符号链接上一步已经解析掉了,读得出目标的就是目录联接),
// 返回换成它的目标之后的路径(联接下面那几层原样带上)。没找到时 found=false。
// 只换成真实存在的目标:卷挂载点也是这种重解析点,读出来的「目标」是 Volume{…}\——不是路径;悬空的链接也一样,
// 换过去就是换到一个到不了的位置,不如保留原来的写法。
func swapJunction(path string) (string, bool) {
	rest := filepath.Base(path)
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if target, err := os.Readlink(dir); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(dir), target)
			}
			if _, err := os.Stat(target); err == nil {
				return filepath.Join(target, rest), true
			}
		}
		if filepath.Dir(dir) == dir {
			return path, false
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// Key Canonical 之后再按平台归一大小写:Windows 的文件名不分大小写,统一小写(按 Unicode 小写,NTFS 自己的对照表
// 在个别非 ASCII 字符上可能不同)。只当 map 的键用,别拿它当路径。
func Key(path string) string {
	real := Canonical(path)
	if runtime.GOOS == "windows" {
		return strings.ToLower(real)
	}
	return real
}
