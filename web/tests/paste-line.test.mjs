import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { intakePreview } from '../admin/exclusive.js';

import { parseLine } from '../admin/paste-line.js';

// internal/store/exclusive_line_test.go reads the same examples.
const examples = JSON.parse(readFileSync(new URL('../../internal/store/testdata/paste-lines.json', import.meta.url), 'utf8'));

test('a pasted line is taken apart as on the server', () => {
  for (const { name, line, email, password, seed, link } of examples) {
    if (email === undefined) {
      assert.doesNotMatch(intakePreview(line), /已填写/, name);
      continue;
    }
    assert.deepEqual(parseLine(line), { email, password, totpSecret: seed, inboxUrl: link }, name);
    assert.equal(intakePreview(line), `o***@example.test · 已填写密码和验证器密钥${link ? '，有取信链接' : ''}`, name);
  }
});
