/** 图标地址写成带引号的 url()：图标会被内联成 data: 地址，里面有引号，不包起来样式就失效。 */
export const iconSrc = (src: string) => ({ '--src': `url("${src}")` })
