import assert from "node:assert/strict";
import test from "node:test";
import { history, redo, undo } from "@codemirror/commands";
import { EditorState, type Transaction } from "@uiw/react-codemirror";
import { fileLineEndings } from "./file-line-endings";

test("文件编辑保留 UTF-8 中文和原有 CRLF，新行沿用原文件换行", () => {
  const doc = "原行\r\n保留𠀀\r\n";
  const endings = fileLineEndings(doc);
  const state = EditorState.create({ doc, extensions: endings.extension });
  const modified = state.update({ changes: { from: 0, to: 2, insert: "修改\n新行" } }).state;
  assert.equal(endings.read(modified), "修改\r\n新行\r\n保留𠀀\r\n");
  const second = modified.update({ changes: { from: modified.doc.length, insert: "文件结尾" } }).state;
  assert.equal(endings.read(second), "修改\r\n新行\r\n保留𠀀\r\n文件结尾");
});

test("一次变更修改多处时保留未涉及的混合换行", () => {
  const doc = "甲\r\n乙\n丙\r丁";
  const endings = fileLineEndings(doc);
  const state = EditorState.create({ doc, extensions: endings.extension });
  const modified = state.update({ changes: [{ from: 2, to: 3, insert: "新乙" }, { from: 6, to: 7, insert: "新丁" }] }).state;
  assert.equal(endings.read(modified), "甲\r\n新乙\n丙\r新丁");
});

test("删除 CR 和 LF 之间的文字后仍保留两个换行，撤销时恢复原样", () => {
  const doc = "甲\r乙\n丙";
  const endings = fileLineEndings(doc);
  let state = EditorState.create({ doc, extensions: [history(), endings.extension] });
  state = state.update({ changes: { from: 2, to: 3 } }).state;
  assert.equal(endings.read(state), "甲\r\n\n丙");
  assert.ok(undo({ state, dispatch: (transaction) => { state = transaction.state; } }));
  assert.equal(endings.read(state), doc);
});

test("部分撤销及重做还原混合换行字节，包括合并的删除操作", () => {
  const doc = "one\r\ntwo\nthree\rfour\r\n";
  const endings = fileLineEndings(doc);
  const editor = {
    state: EditorState.create({ doc, extensions: [history(), endings.extension] }),
    dispatch(transaction: Transaction) {
      editor.state = transaction.state;
    },
  };
  editor.dispatch(editor.state.update({ changes: { from: 0, to: 3, insert: "edited" }, userEvent: "input.paste" }));
  const beforeDelete = endings.read(editor.state);
  const from = editor.state.doc.line(2).to;
  editor.dispatch(editor.state.update({ changes: { from, to: from + 1 }, userEvent: "delete.forward" }));
  editor.dispatch(editor.state.update({ changes: { from: from - 1, to: from }, userEvent: "delete.backward" }));
  const afterDelete = "edited\r\ntwthree\rfour\r\n";
  assert.equal(endings.read(editor.state), afterDelete);
  assert.ok(undo(editor));
  assert.equal(endings.read(editor.state), beforeDelete);
  assert.ok(redo(editor));
  assert.equal(endings.read(editor.state), afterDelete);
  assert.ok(undo(editor));
  assert.ok(undo(editor));
  assert.equal(endings.read(editor.state), doc);
});
