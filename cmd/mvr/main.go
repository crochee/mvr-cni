package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/version"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ipam"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
)

// NetConf 定义我们的 CNI 配置结构
type NetConf struct {
	types.NetConf
	Master       string      `json:"master"`       // 主机接口名称
	Mode         string      `json:"mode"`         // macvlan 模式 (bridge, private, vepa, passthru)
	MTU          int         `json:"mtu"`          // MTU
	IPAM         *IPAMConfig `json:"ipam"`         // IPAM 配置
	ClusterCIDRs []string    `json:"clusterCIDRs"` // 集群CIDR列表，这些流量应该走默认网卡
	IfNamePrefix string      `json:"ifNamePrefix"` // 接口名称前缀，默认为 "net"
}

// IPAMConfig 定义 IPAM 配置
type IPAMConfig struct {
	Type       string        `json:"type"`
	RangeStart string        `json:"rangeStart,omitempty"`
	RangeEnd   string        `json:"rangeEnd,omitempty"`
	Subnet     string        `json:"subnet"`
	Gateway    string        `json:"gateway,omitempty"`
	Routes     []types.Route `json:"routes,omitempty"`
}

// K8sArgs 定义 Kubernetes 参数
type K8sArgs struct {
	types.CommonArgs
	K8S_POD_NAME               types.UnmarshallableString
	K8S_POD_NAMESPACE          types.UnmarshallableString
	K8S_POD_INFRA_CONTAINER_ID types.UnmarshallableString
	K8S_POD_IFNAME             types.UnmarshallableString // 从Pod注解中传递的接口名称
}

func main() {
	skel.PluginMainFuncs(skel.CNIFuncs{
		Add: cmdAdd,
		Del: cmdDel,
		Check: cmdCheck,
		GC: func(_ *skel.CmdArgs) error {
			panic("TODO")
		},
		Status: func(_ *skel.CmdArgs) error {
			panic("TODO")
		},
	}, version.All, "CNI plugin for network with custom routing")
}

func cmdAdd(args *skel.CmdArgs) error {
	// 解析 CNI 配置
	netConf, err := loadNetConf(args.StdinData)
	if err != nil {
		return fmt.Errorf("failed to load netconf: %v", err)
	}

	// 解析 Kubernetes 参数
	k8sArgs := K8sArgs{}
	if err := types.LoadArgs(args.Args, &k8sArgs); err != nil {
		return fmt.Errorf("failed to load k8s args: %v", err)
	}

	// 确定接口名称
	ifName, err := determineInterfaceName(netConf, k8sArgs, args.Netns)
	if err != nil {
		return fmt.Errorf("failed to determine interface name: %v", err)
	}

	// 运行 IPAM 插件获取 IP 地址
	result, err := ipam.ExecAdd(netConf.IPAM.Type, args.StdinData)
	if err != nil {
		return fmt.Errorf("failed to run IPAM plugin: %v", err)
	}

	// 确保在出错时清理 IPAM 分配
	defer func() {
		if err != nil {
			ipam.ExecDel(netConf.IPAM.Type, args.StdinData)
		}
	}()

	// 转换 IPAM 结果
	ipamResult, err := current.NewResultFromResult(result)
	if err != nil {
		return fmt.Errorf("failed to convert IPAM result: %v", err)
	}

	if len(ipamResult.IPs) == 0 {
		return fmt.Errorf("IPAM plugin returned no IP addresses")
	}

	// 获取网络命名空间
	netns, err := ns.GetNS(args.Netns)
	if err != nil {
		return fmt.Errorf("failed to open netns %q: %v", args.Netns, err)
	}
	defer netns.Close()

	// 在主机的网络命名空间中操作
	err = ns.WithNetNSPath("", func(hostNS ns.NetNS) error {
		// 查找主接口
		masterLink, err := netlink.LinkByName(netConf.Master)
		if err != nil {
			return fmt.Errorf("failed to lookup master %q: %v", netConf.Master, err)
		}

		// 创建 macvlan 接口
		mv := &netlink.Macvlan{
			LinkAttrs: netlink.LinkAttrs{
				Name:        ifName, // 使用确定的接口名称
				ParentIndex: masterLink.Attrs().Index,
				MTU:         netConf.MTU,
			},
			Mode: netlink.MACVLAN_MODE_BRIDGE,
		}

		// 根据配置设置模式
		switch netConf.Mode {
		case "private":
			mv.Mode = netlink.MACVLAN_MODE_PRIVATE
		case "vepa":
			mv.Mode = netlink.MACVLAN_MODE_VEPA
		case "passthru":
			mv.Mode = netlink.MACVLAN_MODE_PASSTHRU
		default:
			mv.Mode = netlink.MACVLAN_MODE_BRIDGE
		}

		// 创建接口
		if err := netlink.LinkAdd(mv); err != nil {
			return fmt.Errorf("failed to create macvlan: %v", err)
		}

		// 将接口移动到容器的网络命名空间
		if err := netlink.LinkSetNsFd(mv, int(netns.Fd())); err != nil {
			return fmt.Errorf("failed to move macvlan to netns: %v", err)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// 在容器的网络命名空间中配置接口
	err = netns.Do(func(_ ns.NetNS) error {
		// 查找接口
		link, err := netlink.LinkByName(ifName)
		if err != nil {
			return fmt.Errorf("failed to lookup macvlan interface: %v", err)
		}

		// 启用接口
		if err := netlink.LinkSetUp(link); err != nil {
			return fmt.Errorf("failed to set interface up: %v", err)
		}

		// 添加 IP 地址到接口
		for _, ipConfig := range ipamResult.IPs {
			addr := &netlink.Addr{
				IPNet: &ipConfig.Address,
				Label: "",
			}
			if err := netlink.AddrAdd(link, addr); err != nil {
				return fmt.Errorf("failed to add IP address to interface: %v", err)
			}
		}

		// 添加默认路由到新接口 (低优先级)
		if netConf.IPAM.Gateway != "" {
			gw := net.ParseIP(netConf.IPAM.Gateway)
			if gw == nil {
				return fmt.Errorf("failed to parse gateway IP %s", netConf.IPAM.Gateway)
			}

			// 添加低优先级默认路由到新接口
			defaultRoute := netlink.Route{
				Dst:       nil, // 默认路由
				Gw:        gw,
				LinkIndex: link.Attrs().Index,
				Priority:  100, // 低优先级
			}
			if err := netlink.RouteAdd(&defaultRoute); err != nil && !os.IsExist(err) {
				return fmt.Errorf("failed to add default route: %v", err)
			}
		}

		// 添加特定 CIDR 的路由，确保它们走默认网卡 (eth0)
		for _, cidr := range netConf.ClusterCIDRs {
			_, dst, err := net.ParseCIDR(cidr)
			if err != nil {
				return fmt.Errorf("failed to parse cluster CIDR %s: %v", cidr, err)
			}

			// 查找默认网卡 (eth0)
			eth0, err := findDefaultInterface()
			if err != nil {
				return fmt.Errorf("failed to find default interface: %v", err)
			}

			// 添加路由规则：特定 CIDR 的流量走 eth0
			route := netlink.Route{
				Dst:       dst,
				LinkIndex: eth0.Attrs().Index,
				Scope:     netlink.SCOPE_LINK,
			}
			if err := netlink.RouteAdd(&route); err != nil && !os.IsExist(err) {
				return fmt.Errorf("failed to add route for %s: %v", cidr, err)
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	// 将接口信息添加到结果中，以便后续使用
	ipamResult.Interfaces = append(ipamResult.Interfaces, &current.Interface{
		Name: ifName,
	})

	// 构建 CNI 结果
	return types.PrintResult(ipamResult, netConf.CNIVersion)
}

func cmdDel(args *skel.CmdArgs) error {
	// 解析 CNI 配置
	netConf, err := loadNetConf(args.StdinData)
	if err != nil {
		return fmt.Errorf("failed to load netconf: %v", err)
	}

	// 解析 Kubernetes 参数
	k8sArgs := K8sArgs{}
	if err := types.LoadArgs(args.Args, &k8sArgs); err != nil {
		return fmt.Errorf("failed to load k8s args: %v", err)
	}

	// 尝试确定接口名称
	var ifName string
	if string(k8sArgs.K8S_POD_IFNAME) != "" {
		ifName = string(k8sArgs.K8S_POD_IFNAME)
	} else {
		// 如果没有指定，尝试从存储的数据中获取，或者使用默认逻辑
		ifName = findInterfaceNameFromPrevResult(args.Netns)
		if ifName == "" {
			ifName = netConf.IfNamePrefix + "1" // 默认值
		}
	}

	// 运行 IPAM 清理
	if err := ipam.ExecDel(netConf.IPAM.Type, args.StdinData); err != nil {
		return fmt.Errorf("failed to run IPAM plugin: %v", err)
	}

	// 如果提供了网络命名空间，尝试清理接口
	if args.Netns != "" {
		netns, err := ns.GetNS(args.Netns)
		if err != nil {
			// 如果无法获取网络命名空间，可能已经不存在了，这不是错误
			return nil
		}
		defer netns.Close()

		err = netns.Do(func(_ ns.NetNS) error {
			// 查找并删除接口
			link, err := netlink.LinkByName(ifName)
			if err != nil {
				// 接口可能已经被删除，这不是错误
				return nil
			}

			return netlink.LinkDel(link)
		})
		if err != nil {
			return err
		}
	}

	return nil
}

func cmdCheck(args *skel.CmdArgs) error {
	// 实现可选的检查功能
	return nil
}

func loadNetConf(bytes []byte) (*NetConf, error) {
	netConf := &NetConf{
		IfNamePrefix: "net", // 默认接口名称前缀
	}
	if err := json.Unmarshal(bytes, netConf); err != nil {
		return nil, err
	}

	// 设置默认值
	if netConf.Mode == "" {
		netConf.Mode = "bridge"
	}

	if netConf.MTU == 0 {
		netConf.MTU = 1500
	}

	return netConf, nil
}

// determineInterfaceName 确定要使用的接口名称
func determineInterfaceName(netConf *NetConf, k8sArgs K8sArgs, netnsPath string) (string, error) {
	// 1. 首先检查是否在K8S参数中指定了接口名称
	if string(k8sArgs.K8S_POD_IFNAME) != "" {
		// 验证指定的接口名称是否可用
		if available, err := isInterfaceNameAvailable(string(k8sArgs.K8S_POD_IFNAME), netnsPath); available {
			return string(k8sArgs.K8S_POD_IFNAME), nil
		} else if err != nil {
			return "", fmt.Errorf("failed to check interface availability: %v", err)
		}
		// 如果指定名称不可用，继续尝试其他名称
	}

	// 2. 尝试使用默认命名模式 (net1, net2, net3...)
	baseName := netConf.IfNamePrefix
	for i := 1; i <= 100; i++ { // 最多尝试100个接口名称
		ifName := baseName + strconv.Itoa(i)
		if available, err := isInterfaceNameAvailable(ifName, netnsPath); available {
			return ifName, nil
		} else if err != nil {
			return "", fmt.Errorf("failed to check interface availability: %v", err)
		}
		// 如果名称不可用，继续尝试下一个
	}

	return "", fmt.Errorf("could not find available interface name after 100 attempts")
}

// isInterfaceNameAvailable 检查接口名称是否可用
func isInterfaceNameAvailable(ifName, netnsPath string) (bool, error) {
	// 如果网络命名空间路径为空，无法检查，假设名称可用
	if netnsPath == "" {
		return true, nil
	}

	netns, err := ns.GetNS(netnsPath)
	if err != nil {
		return false, err
	}
	defer netns.Close()

	var available bool
	err = netns.Do(func(_ ns.NetNS) error {
		_, err := netlink.LinkByName(ifName)
		if err != nil {
			// 如果错误是"Link not found"，则名称可用
			if strings.Contains(err.Error(), "Link not found") {
				available = true
				return nil
			}
			return err
		}
		// 找到了同名接口，名称不可用
		available = false
		return nil
	})

	return available, err
}

// findDefaultInterface 查找默认接口
func findDefaultInterface() (netlink.Link, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("failed to list interfaces: %v", err)
	}

	// 优先查找 eth0
	for _, l := range links {
		if l.Attrs().Name == "eth0" {
			return l, nil
		}
	}

	// 如果没有 eth0，查找第一个非-lo接口
	for _, l := range links {
		if l.Attrs().Name != "lo" {
			return l, nil
		}
	}

	return nil, fmt.Errorf("no suitable default interface found")
}

// findInterfaceNameFromPrevResult 尝试从先前的结果中查找接口名称
func findInterfaceNameFromPrevResult(netnsPath string) string {
	// 这是一个简化实现，实际中可能需要更复杂的逻辑来存储和检索接口信息
	// 例如，可以将接口信息存储在/var/lib/cni/results/目录下

	// 这里我们尝试通过检查网络命名空间中的接口来推断
	netns, err := ns.GetNS(netnsPath)
	if err != nil {
		return ""
	}
	defer netns.Close()

	var ifName string
	netns.Do(func(_ ns.NetNS) error {
		links, err := netlink.LinkList()
		if err != nil {
			return err
		}

		// 查找名称以"net"开头的接口
		for _, l := range links {
			if strings.HasPrefix(l.Attrs().Name, "net") {
				ifName = l.Attrs().Name
				return nil
			}
		}
		return nil
	})

	return ifName
}
