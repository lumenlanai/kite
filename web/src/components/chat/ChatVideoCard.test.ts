// @vitest-environment jsdom
// 覆盖视频首帧和文件状态下的播放按钮、时长、副行与可点状态。
import { expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { locale } from '../../i18n'
import ChatVideoCard from './ChatVideoCard.vue'
import { videoSubline } from './fileCardText'
import type { VideoView } from './chatVideos'
import type { FileCardState } from './useFileProbe'

type Row = { view: VideoView; state: FileCardState; playable: boolean; tag: 'button' | 'span'; play: boolean; dur: string; click: 'play' | 'download' | null; dl: boolean; sub: [string, string] }

it.each<[string, Row]>([
  ['就绪：首帧 + 时长，点画面播放', { view: { frame: 'ready', url: 'blob:a', durationMs: 4000 }, state: 'ok', playable: true, tag: 'button', play: true, dur: '0:04', click: 'play', dl: true, sub: ['视频 · 743 KB', 'Video · 743 KB'] }],
  ['加载中：有播放钮、没有时长', { view: { frame: 'loading' }, state: 'ok', playable: true, tag: 'button', play: true, dur: '', click: 'play', dl: true, sub: ['视频 · 743 KB', 'Video · 743 KB'] }],
  ['不自动取：深色底 + 播放钮，时长按缓存显示', { view: { frame: 'none', durationMs: 3725000 }, state: 'ok', playable: true, tag: 'button', play: true, dur: '1:02:05', click: 'play', dl: true, sub: ['视频 · 743 KB', 'Video · 743 KB'] }],
  ['时长不是有限数（现录的流）：不显示', { view: { frame: 'ready', durationMs: Infinity }, state: 'ok', playable: true, tag: 'button', play: true, dur: '', click: 'play', dl: true, sub: ['视频 · 743 KB', 'Video · 743 KB'] }],
  ['浏览器放不了：没有播放钮，点画面是下载', { view: { frame: 'unsupported' }, state: 'ok', playable: false, tag: 'button', play: false, dur: '', click: 'download', dl: true, sub: ['视频 · 浏览器放不了这种格式', "Video · Can't play in the browser"] }],
  ['超过 512 MB：点画面是下载', { view: { frame: 'too_large' }, state: 'ok', playable: false, tag: 'button', play: false, dur: '', click: 'download', dl: true, sub: ['视频 · 743 KB · 下载后观看', 'Video · 743 KB · Download to watch'] }],
  ['电脑离线：保留已取到的首帧，不可点、没有下载钮', { view: { frame: 'ready', durationMs: 4000 }, state: 'offline', playable: false, tag: 'span', play: false, dur: '0:04', click: null, dl: false, sub: ['电脑离线', 'Computer offline'] }],
  ['已删除：不可点、没有下载钮', { view: { frame: 'none' }, state: 'missing', playable: false, tag: 'span', play: false, dur: '', click: null, dl: false, sub: ['已删除', 'Deleted'] }],
])('%s', async (_name, r) => {
  for (const [i, lang] of (['zh', 'en'] as const).entries()) {
    locale.value = lang
    const subline = videoSubline({ state: r.state, frame: r.view.frame, size: 743 * 1024 })
    expect(subline).toBe(r.sub[i])
    const w = mount(ChatVideoCard, { props: { name: 'clip.mp4', format: 'video', size: 743 * 1024, subline, state: r.state, view: r.view, playable: r.playable } })
    const frame = w.get('[data-testid="chat-video-frame"]')
    expect(frame.element.tagName.toLowerCase()).toBe(r.tag)
    expect(w.find('.cvc-play').exists()).toBe(r.play)
    expect(w.find('[data-testid="chat-video-duration"]').exists() ? w.get('[data-testid="chat-video-duration"]').text() : '').toBe(r.dur)
    expect(w.get('[data-testid="chat-video-sub"]').text()).toBe(r.sub[i])
    expect(w.find('[data-testid="chat-video-download"]').exists()).toBe(r.dl)
    await frame.trigger('click')
    expect(Object.keys(w.emitted()).filter((k) => k === 'play' || k === 'download')).toEqual(r.click ? [r.click] : [])
    if (r.dl) {
      await w.get('[data-testid="chat-video-download"]').trigger('click')
      expect(w.emitted('download')).toHaveLength(r.click === 'download' ? 2 : 1)
      expect(w.emitted('play')?.length ?? 0).toBe(r.click === 'play' ? 1 : 0)
    }
  }
})
