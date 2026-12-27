import assert from 'node:assert/strict'
import test from 'node:test'
import { isAdminPasswordLengthValid } from './adminPassword.ts'

test('管理员密码按 Unicode 码点计数，允许 8–128 个字符', () => {
  for (const char of ['a', '界', '🧪']) {
    for (const [length, valid] of [[7, false], [8, true], [128, true], [129, false]]) {
      assert.equal(isAdminPasswordLengthValid(char.repeat(length)), valid, `${char} × ${length}`)
    }
  }
})
