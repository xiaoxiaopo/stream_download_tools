//go:build windows

package desktop

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// runPowerShell 隐藏控制台窗口执行一段 PowerShell 脚本，返回去掉末尾换行的标准输出。
//
//   - -STA 是 WinForms 对话框的必需条件，缺省的 MTA 会导致弹窗异常；
//   - 显式把输出编码设为 UTF-8，否则中文路径会变成乱码。
func runPowerShell(script string) (string, error) {
	script = "Add-Type -AssemblyName System.Windows.Forms; " +
		"[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false); " +
		"[System.Windows.Forms.Application]::EnableVisualStyles(); " + script
	cmd := exec.Command("powershell.exe", "-NoProfile", "-STA", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(output), "\r\n"), nil
}

// psQuote 把字符串转成 PowerShell 单引号字符串字面量。
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// topMostOwner 是一个看不见的置顶窗口，作为对话框的所有者，
// 让选择框出现在 HLSGo 窗口前面，而不是被挡在后面。
const topMostOwner = "$owner = New-Object System.Windows.Forms.Form -Property @{TopMost = $true; ShowInTaskbar = $false}; "

// pickNativeFolder 弹出 Windows 原生文件夹选择框，用户取消时返回空串和 nil。
func pickNativeFolder(title string) (string, error) {
	path, err := runPowerShell(topMostOwner +
		"$picker = New-Object System.Windows.Forms.FolderBrowserDialog; " +
		"$picker.Description = " + psQuote(title) + "; " +
		"$picker.ShowNewFolderButton = $true; " +
		"if ($picker.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($picker.SelectedPath) }")
	if err != nil {
		return "", fmt.Errorf("打开文件夹选择框失败：%w", err)
	}
	return path, nil
}

// pickNativeFile 弹出 Windows 原生文件选择框，filter 形如 "文本 (*.txt)|*.txt"，用户取消时返回空串。
func pickNativeFile(title, filter string) (string, error) {
	path, err := runPowerShell(topMostOwner +
		"$picker = New-Object System.Windows.Forms.OpenFileDialog; " +
		"$picker.Title = " + psQuote(title) + "; " +
		"$picker.Filter = " + psQuote(filter) + "; " +
		"if ($picker.ShowDialog($owner) -eq [System.Windows.Forms.DialogResult]::OK) { [Console]::Out.Write($picker.FileName) }")
	if err != nil {
		return "", fmt.Errorf("打开文件选择框失败：%w", err)
	}
	return path, nil
}

// openInExplorer 在资源管理器里显示 path：是文件就打开所在文件夹并选中它，
// 是文件夹就直接打开；路径不存在时往上找到第一个存在的文件夹打开。
func openInExplorer(path string) error {
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		return exec.Command("explorer.exe", "/select,", path).Start()
	}
	dir := path
	for {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return exec.Command("explorer.exe", dir).Start()
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return fmt.Errorf("找不到文件夹：%s", path)
		}
		dir = parent
	}
}

// openURL 用系统默认浏览器打开网址。
func openURL(u string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
}
