// 应用界面的外观：把云鸢当前主题映射成 MCP Apps 的标准变量，握手时交给应用（hostContext.styles.variables），
// 主题切换时再发一次。应用只认标准变量（或样式库的 --k-* 别名），不认云鸢私有变量名。
// 样式库 tokens.css 里的默认值取自同一张映射在两套主题下的结果。

/** 标准变量 → 云鸢主题变量（var 名）；以「@」开头的是直接给值。 */
const HOST_STYLE_VARIABLES: Record<string, string> = {
  '--color-background-primary': '--paper',
  '--color-background-secondary': '--paper-2',
  '--color-background-tertiary': '--paper-3',
  '--color-background-inverse': '--ink',
  '--color-background-ghost': '@transparent',
  '--color-background-info': '--azure-wash',
  '--color-background-danger': '--verm-wash',
  '--color-background-success': '--teal-wash',
  '--color-background-warning': '--gold-wash',
  '--color-background-disabled': '--paper-3',
  '--color-text-primary': '--ink',
  '--color-text-secondary': '--ink-2',
  '--color-text-tertiary': '--ink-faint',
  '--color-text-inverse': '--paper',
  '--color-text-ghost': '--ink-faint',
  '--color-text-info': '--azure-ink',
  '--color-text-danger': '--verm-ink',
  '--color-text-success': '--teal-ink',
  '--color-text-warning': '--gold-ink',
  '--color-text-disabled': '--ink-faint',
  '--color-border-primary': '--line',
  '--color-border-secondary': '--line-2',
  '--color-border-tertiary': '--line-2',
  '--color-border-inverse': '--ink-2',
  '--color-border-ghost': '@transparent',
  '--color-border-info': '--azure-soft',
  '--color-border-danger': '--vermilion',
  '--color-border-success': '--teal',
  '--color-border-warning': '--gold-line',
  '--color-border-disabled': '--line-2',
  '--color-ring-primary': '--azure-strong',
  '--color-ring-secondary': '--line',
  '--color-ring-inverse': '--paper',
  '--color-ring-info': '--azure',
  '--color-ring-danger': '--vermilion',
  '--color-ring-success': '--teal',
  '--color-ring-warning': '--gold',
  '--font-sans': '--sans',
  '--font-mono': '--mono',
}

/** 不随主题变的标准变量（字重、字号、行高、圆角、描边宽度）。 */
const FIXED_VARIABLES: Record<string, string> = {
  '--font-weight-normal': '400',
  '--font-weight-medium': '500',
  '--font-weight-semibold': '600',
  '--font-weight-bold': '700',
  '--font-text-xs-size': '12px',
  '--font-text-sm-size': '13px',
  '--font-text-md-size': '15px',
  '--font-text-lg-size': '18px',
  '--font-heading-xs-size': '13px',
  '--font-heading-sm-size': '15px',
  '--font-heading-md-size': '18px',
  '--font-heading-lg-size': '20px',
  '--font-heading-xl-size': '24px',
  '--font-heading-2xl-size': '28px',
  '--font-heading-3xl-size': '32px',
  '--font-text-xs-line-height': '1.5',
  '--font-text-sm-line-height': '1.5',
  '--font-text-md-line-height': '1.6',
  '--font-text-lg-line-height': '1.5',
  '--font-heading-xs-line-height': '1.4',
  '--font-heading-sm-line-height': '1.4',
  '--font-heading-md-line-height': '1.4',
  '--font-heading-lg-line-height': '1.3',
  '--font-heading-xl-line-height': '1.3',
  '--font-heading-2xl-line-height': '1.2',
  '--font-heading-3xl-line-height': '1.2',
  '--border-radius-xs': '4px',
  '--border-radius-sm': '6px',
  '--border-radius-md': '8px',
  '--border-radius-lg': '12px',
  '--border-radius-xl': '16px',
  '--border-radius-full': '9999px',
  '--border-width-regular': '1px',
}

/** 阴影基色随主题（--shadow-rgb），其余固定。 */
function shadows(shadowRgb: string): Record<string, string> {
  const rgb = shadowRgb || '24,34,46'
  return {
    '--shadow-hairline': `0 0 0 1px rgba(${rgb}, .08)`,
    '--shadow-sm': `0 1px 2px rgba(${rgb}, .08)`,
    '--shadow-md': `0 4px 12px -2px rgba(${rgb}, .16)`,
    '--shadow-lg': `0 24px 60px -16px rgba(${rgb}, .45)`,
  }
}

/** 读当前主题的取值函数（给 `--paper` 这样的名字，回具体值）。 */
type ReadThemeVar = (name: string) => string

/** 按当前主题生成交给应用的全部标准变量。 */
export function hostStyleVariables(read: ReadThemeVar): Record<string, string> {
  const out: Record<string, string> = { ...FIXED_VARIABLES, ...shadows(read('--shadow-rgb')) }
  for (const [standard, source] of Object.entries(HOST_STYLE_VARIABLES)) {
    out[standard] = source.startsWith('@') ? source.slice(1) : read(source)
  }
  return out
}

/** 从文档根读云鸢主题变量。 */
export function readDocumentThemeVar(name: string): string {
  return getComputedStyle(document.documentElement).getPropertyValue(name).trim()
}
