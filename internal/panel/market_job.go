package panel

// 应用商店"装整套软件"改后台跑。
//
// 以前点「安装」是一个普通的同步接口：apt 装包、systemctl 起服务全在请求里干，
// 而这条路又在全局写锁里——装个 PHP 扩展或整套环境，全站面板跟着等几分钟，
// 用户以为面板死了，关了浏览器也不知道到底装没装成。
//
// 现在：点一下立刻回话，进度写在这份内存状态里，页面每隔两秒来问一次。
// 装的活跑在后台协程里，全程不碰全局写锁（通用的壳在 bgjob.go）。

var marketJob = &bgJobState{}

// marketInstallRun 真干活的入口。抽成变量：测试里换成假的，
// 免得点一下真去 apt 装东西，也方便在假活里验"跑的时候全局锁是空的"。
var marketInstallRun = marketInstallSteps

// startMarketInstall 把安装丢到后台，立刻返回。已经在装别的时候返回 false。
func startMarketInstall(key, name, user string) bool {
	return startBGJob(marketJob, key, name, user, "应用商店安装", func(stage func(string)) error {
		return marketInstallRun(key, stage)
	})
}

// marketCompName 按 key 找组件显示名，找不到就原样给 key。
func marketCompName(key string) string {
	for i := range marketComps {
		if marketComps[i].Key == key {
			return marketComps[i].Name
		}
	}
	return key
}
