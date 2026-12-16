/**
 * 常规偏好（播放行为开关）。
 *
 * 与 perf / theme 一样保存在 localStorage：它们描述"这台设备怎么放"，
 * 而不是"这个账号听什么"，所以跟随浏览器而不是账号，手机和电脑可以不同。
 * initPrefs 必须先于 initPlayer 执行——restore() 要读这些值决定是否续播。
 */

const KEY = 'mrome.prefs.v1'

export const prefs = $state({
  autoplay: true, // 打开页面后自动继续上次的播放
  rememberProgress: true, // 从上次的位置继续，关闭则每次从头播放
  titleNowPlaying: true // 在浏览器标签页标题中显示正在播放的歌曲
})

export function setPref(key, value) {
  if (!(key in prefs) || typeof value !== typeof prefs[key]) return
  prefs[key] = value
  try {
    localStorage.setItem(
      KEY,
      JSON.stringify({
        autoplay: prefs.autoplay,
        rememberProgress: prefs.rememberProgress,
        titleNowPlaying: prefs.titleNowPlaying
      })
    )
  } catch {
    /* 私密模式等存储不可用：仅本次会话生效 */
  }
}

export function initPrefs() {
  try {
    const saved = JSON.parse(localStorage.getItem(KEY) || 'null')
    if (saved && typeof saved === 'object') {
      if (typeof saved.autoplay === 'boolean') prefs.autoplay = saved.autoplay
      if (typeof saved.rememberProgress === 'boolean') prefs.rememberProgress = saved.rememberProgress
      if (typeof saved.titleNowPlaying === 'boolean') prefs.titleNowPlaying = saved.titleNowPlaying
    }
  } catch {
    /* 忽略损坏的历史数据 */
  }
}
