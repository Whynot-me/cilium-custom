// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

//go:build linux

package bandwidth

import "testing"

// fakeSpeed 提供受控的链路速率读取，用于测试 C 探测而不触碰真实 sysfs。
type fakeSpeed struct {
	speeds map[string]int // Mbps，<0 或 缺失表示读取失败
}

func (f fakeSpeed) linkSpeedMbps(dev string) (int, error) {
	v, ok := f.speeds[dev]
	if !ok || v < 0 {
		return 0, errLinkSpeedUnavailable
	}
	return v, nil
}

// 单设备：C = speed(bytes/sec) × k。
func TestNodeCapacity_SingleDevice(t *testing.T) {
	r := fakeSpeed{speeds: map[string]int{"eth0": 1000}} // 1000 Mbps
	// 1000 Mbps = 1000*1e6/8 = 125_000_000 bytes/sec; ×0.9 = 112_500_000
	c, err := computeNodeCapacity([]string{"eth0"}, 0.9, r.linkSpeedMbps)
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
	want := uint64(float64(1000*1_000_000/8) * 0.9)
	if c != want {
		t.Fatalf("C = %d, want %d", c, want)
	}
}

// 多设备：取速率之和再乘系数。
func TestNodeCapacity_MultiDeviceSum(t *testing.T) {
	r := fakeSpeed{speeds: map[string]int{"eth0": 1000, "eth1": 1000}}
	c, err := computeNodeCapacity([]string{"eth0", "eth1"}, 0.5, r.linkSpeedMbps)
	if err != nil {
		t.Fatalf("意外错误: %v", err)
	}
	want := uint64(float64(2*1000*1_000_000/8) * 0.5)
	if c != want {
		t.Fatalf("C = %d, want %d", c, want)
	}
}

// 探测失败（虚拟网卡返回 -1）：返回错误，调用方据此回退纯 limit。
func TestNodeCapacity_ProbeFailureFallsBack(t *testing.T) {
	r := fakeSpeed{speeds: map[string]int{"veth0": -1}}
	_, err := computeNodeCapacity([]string{"veth0"}, 0.9, r.linkSpeedMbps)
	if err == nil {
		t.Fatalf("探测失败时应返回错误以回退纯 limit")
	}
}

// 无设备：返回错误。
func TestNodeCapacity_NoDevices(t *testing.T) {
	r := fakeSpeed{speeds: map[string]int{}}
	_, err := computeNodeCapacity(nil, 0.9, r.linkSpeedMbps)
	if err == nil {
		t.Fatalf("无可用设备时应返回错误")
	}
}

// 部分设备可读：跳过不可读的，累加可读的，只要至少一个成功即可。
func TestNodeCapacity_PartialReadable(t *testing.T) {
	r := fakeSpeed{speeds: map[string]int{"eth0": 1000, "veth0": -1}}
	c, err := computeNodeCapacity([]string{"eth0", "veth0"}, 1.0, r.linkSpeedMbps)
	if err != nil {
		t.Fatalf("至少一个设备可读时不应失败: %v", err)
	}
	want := uint64(1000 * 1_000_000 / 8)
	if c != want {
		t.Fatalf("C = %d, want %d", c, want)
	}
}

// 虚拟设备过滤已知的虚拟设备类型。
func TestIsVirtualDevice_KnownVirtualTypes(t *testing.T) {
	virtualTypes := []string{
		"veth", "tun", "tap",
		"bridge", "openvswitch",
		"geneve", "vxlan",
		"ipoib", "dummy", "wireguard",
		"can", "macvlan", "macvtap", "batadv", "bonding",
	}
	for _, tt := range virtualTypes {
		if !isVirtualDevice(tt) {
			t.Errorf("isVirtualDevice(%q) = false, want true", tt)
		}
	}
}

// 物理设备类型（空字符串或未知类型）不被标记为虚拟设备。
func TestIsVirtualDevice_PhysicalTypes(t *testing.T) {
	physicalTypes := []string{
		"", "ethernet", "wlan", "eth",
	}
	for _, tt := range physicalTypes {
		if isVirtualDevice(tt) {
			t.Errorf("isVirtualDevice(%q) = true, want false", tt)
		}
	}
}
