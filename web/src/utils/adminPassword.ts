const minLength = 8
const maxLength = 128

export const adminPasswordLengthMessage = `密码长度需在 ${minLength} 到 ${maxLength} 个字符之间`
export const adminPasswordPlaceholder = `至少 ${minLength} 个字符`

export function isAdminPasswordLengthValid(value: string): boolean {
  // Iterate by Unicode code point, like Go's utf8.RuneCountInString.
  const length = [...value].length
  return length >= minLength && length <= maxLength
}
