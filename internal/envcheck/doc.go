// Package envcheck 检测本机 Ollama、已准备的 Python 运行时和生产沙箱。
//
// 它只调用这三项的生产入口，不 import mygo，也不改环境：
// 不调用 pyrt.Config.Ensure，不执行 ollama pull，不拉起 Ollama，除本机回环上的 Ollama 外不联网。
// Python 未就绪时沙箱项标成被阻塞，不另跑沙箱、也不把那次失败说成沙箱坏了。
package envcheck
