// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// errLinkSpeedUnavailable 表示无法从 sysfs 读取某设备的链路速率
// （虚拟网卡、绑定口或驱动未上报时常见，sysfs 返回 -1 或读取出错）。
var errLinkSpeedUnavailable = errors.New("link speed unavailable")

// virtualDeviceTypes 是已知的虚拟设备类型集合。这些设备不应作为节点容量
// 的测量依据（它们的 sysfs speed 可能不反映真实物理链路速率）。
var virtualDeviceTypes = map[string]struct{}{
	"veth":        {},
	"tun":         {},
	"tap":         {},
	"bridge":      {},
	"openvswitch": {},
	"geneve":      {},
	"vxlan":       {},
	"ipoib":       {},
	"dummy":       {},
	"wireguard":   {},
	"can":         {},
	"macvlan":     {},
	"macvtap":     {},
	"batadv":      {},
	"bonding":     {},
}

// isVirtualDevice 判断给定的设备类型是否为已知虚拟设备类型。
func isVirtualDevice(devType string) bool {
	_, ok := virtualDeviceTypes[devType]
	return ok
}

// linkSpeedReader 读取指定网卡的链路速率（Mbps）。抽出为函数类型便于测试注入。
type linkSpeedReader func(dev string) (int, error)

// sysfsLinkSpeedMbps 从 /sys/class/net/<dev>/speed 读取链路速率（Mbps）。
// 该文件由驱动填充，虚拟设备通常返回 -1 或不可读，此时返回
// errLinkSpeedUnavailable。
func sysfsLinkSpeedMbps(dev string) (int, error) {
	path := fmt.Sprintf("/sys/class/net/%s/speed", dev)
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %v", errLinkSpeedUnavailable, path, err)
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("%w: %s: parse %q: %v", errLinkSpeedUnavailable, path, string(data), err)
	}
	if v <= 0 {
		return 0, fmt.Errorf("%w: %s reported %d", errLinkSpeedUnavailable, path, v)
	}
	return v, nil
}

// computeNodeCapacity 计算节点可分配 egress 带宽 C（bytes/sec）。
//
// 对每个 egress 设备读取链路速率并累加（多出口设备求和），换算为 bytes/sec
// 后乘以系数 fraction（k∈(0,1]，为 host 自身流量预留 (1-k)）。
//
// 只要至少一个设备可读就返回成功，跳过不可读的设备（虚拟/绑定口）。若所有
// 设备都不可读，返回错误，调用方据此回退到纯 limit 行为并告警。
func computeNodeCapacity(devs []string, fraction float64, read linkSpeedReader) (uint64, error) {
	var totalMbps uint64
	var readable int
	for _, dev := range devs {
		mbps, err := read(dev)
		if err != nil {
			continue
		}
		totalMbps += uint64(mbps)
		readable++
	}
	if readable == 0 {
		return 0, fmt.Errorf("%w: no egress device with a readable link speed among %v", errLinkSpeedUnavailable, devs)
	}
	// Mbps -> bytes/sec: ×1e6 bits / 8.
	bytesPerSec := totalMbps * 1_000_000 / 8
	c := uint64(float64(bytesPerSec) * fraction)
	return c, nil
}
