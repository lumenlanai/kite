// 中文断行：末尾 4 个字绑在一起不拆行，末行不会只剩一两个字（孤字）；英文则把最后两个词绑在一起。
// 用法：模板里 {{ head }}<span class="nw">{{ tail }}</span>（.nw { white-space: nowrap }）。
export function splitTail(text: string): [string, string] {
  if (/[一-鿿]/.test(text)) {
    const cut = Math.max(0, text.length - 4)
    return [text.slice(0, cut), text.slice(cut)]
  }
  const words = text.split(' ')
  return words.length > 3 ? [`${words.slice(0, -2).join(' ')} `, words.slice(-2).join(' ')] : ['', text]
}
