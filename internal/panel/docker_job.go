package panel

// Docker 这一页的三件事：装 Docker、启动服务、启停某个容器。
//
// 以前它们都是同步请求，而且整段占着全局写锁：装 Docker 要 dnf/apt 装几百兆、
// 起服务要等十几秒轮询、启停容器要等 docker 回话（慢的时候几十秒）。
// 点一下，全站面板跟着等；用户关掉页面也不知道到底成没成。
//
// 现在统一走 bgJobState：点一下只做校验和占坑，活丢后台跑，页面轮询 /api/docker/job。
// 三件事共用一份任务状态——它们都动同一个 Docker，本来就不该同时干两件。

var dockerJob = &bgJobState{}

// dockerInstalledCheck 问"这台机器上装没装 Docker"（单测里换成假的，
// 免得跑测试的那台机器装了 Docker 就测不成装的那条路）。
var dockerInstalledCheck = dockerInstalled

// dockerInstallRun 装 Docker 的真活，带进度（单测里换成假的）。
var dockerInstallRun = func(stage func(string)) error {
	if err := dockerInstall(stage); err != nil {
		return err
	}
	dockerJob.setFinal("Docker 装好了，已经跑起来")
	return nil
}

// dockerDaemonRun 把已经装好但没跑的服务拉起来。
var dockerDaemonRun = func(stage func(string)) error {
	stage("正在启动 Docker 服务（起不来会退到受限模式再试一次）")
	if err := startDockerDaemon(); err != nil {
		return err
	}
	dockerJob.setFinal("Docker 服务已启动")
	return nil
}

// dockerActionRun 真正动容器的那一步（单测里换成假的，免得碰真 docker）。
var dockerActionRun = dockerAction

// dockerCtlRun 启停/重启一个容器。
var dockerCtlRun = func(id, action string) func(stage func(string)) error {
	return func(stage func(string)) error {
		stage("正在" + dockerCtlZh(action) + "容器 " + id)
		if err := dockerActionRun(id, action); err != nil {
			return err
		}
		dockerJob.setFinal("已" + dockerCtlZh(action))
		return nil
	}
}

// dockerCtlZh 把动作翻成页面上能看懂的两个字。
func dockerCtlZh(action string) string {
	switch action {
	case "start":
		return "启动"
	case "stop":
		return "停止"
	case "restart":
		return "重启"
	}
	return action
}
