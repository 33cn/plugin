[![API Reference](
https://camo.githubusercontent.com/915b7be44ada53c290eb157634330494ebe3e30a/68747470733a2f2f676f646f632e6f72672f6769746875622e636f6d2f676f6c616e672f6764646f3f7374617475732e737667
)](https://godoc.org/github.com/33cn/plugin)
[![ci_base](https://github.com/33cn/plugin/actions/workflows/build.yml/badge.svg?branch=master)](https://github.com/33cn/plugin/actions/workflows/build.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/33cn/plugin?branch=master)](https://goreportcard.com/report/github.com/33cn/plugin)
[![codecov](https://codecov.io/gh/33cn/plugin/branch/master/graph/badge.svg)](https://codecov.io/gh/33cn/plugin)

# chain33 官方插件系统（v1.77.4）

* chain33地址: https://github.com/33cn/chain33
* chain33官网: https://chain.33.cn

### 环境


```
golang1.19+

```

#### 支持make file的平台

```
//开启mod功能
export GO111MODULE=on

//国内用户需要导入阿里云代理，用于下载依赖包
export GOPROXY=https://mirrors.aliyun.com/goproxy

make
```
就可以完成编译安装

```
注意：国内用户需要导入一下代理，才能获取依赖包，mod功能在Makefile中默认开启
```

## 运行

```
./chain33 -f chain33.toml
```
注意，默认配置会连接chain33 测试网络

## 注意:

使用mod管理依赖包，主要就是翻墙问题
为了解决包依赖翻墙下载问题，我们提供了阿里云代理。


## RGB 跨链桥（XBTC / RGB20）

`rgbx` 跨链桥的文档入口见 [docs/rgbx-bridge/README.md](docs/rgbx-bridge/README.md)，包含系统设计、部署与运维、监控对账、前端对接、演示联调与后续规划。

## 贡献代码：

详细的细节步骤可以见 https://github.com/33cn/chain33
这里只是简单的步骤：

#### 准备阶段:

* 首先点击 右上角的 fork 图标， 把chain33 fork 到自己的分支 比如我的是 vipwzw/plugin
* `git clone https://github.com/vipwzw/plugin.git $GOPATH/src/github.com/33cn/plugin`

```
注意：这里要 clone 到 $GOPATH/src/github.com/33cn/plugin, 否则go 包路径会找不到
```

clone 完成后，执行
```
make addupstream
```

#### 创建分支准备开发新功能

```
make branch b=branch_dev_name
```
#### 提交代码

```
make push b=branch_dev_name m="hello world"
```
如果m不设置，那么不会执行 git commit 的命令

#### 测试代码
类似plugin/dapp/relay,在cmd目录下编写自己插件的Makefile和build.sh
在build目录下写testcase和相关的Dockerfile和docker-compose配置文件,
testcase的规则参考plugin/dapp/testcase_compose_rule.md

CI 全部由 GitHub Actions 驱动（`.github/workflows/`）。新增 dapp 的 testcase 后，
在 `.github/workflows/ci_dapps.yml` 的 matrix 里加一行 `- dapp: <name>` 即可，
本地可用 `make docker-compose dapp=<name>` 复现，`make docker-compose-down dapp=<name>` 清理。
