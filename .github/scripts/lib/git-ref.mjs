// git-ref.mjs — the one check on a ref read from outside a script (a dispatch
// input) before it becomes a git argument.
//
// Exports:
//   checkRef(ref, label)   ref itself when it is a tag, branch or commit SHA
//                          (letters, digits, `.`, `_`, `/`, `-`, not starting
//                          with a punctuation character); throws otherwise, so
//                          an option (`--upload-pack=…`) or a refspec (`a:b`)
//                          never reaches git.

const REF_PATTERN = /^[A-Za-z0-9][A-Za-z0-9._/-]*$/;

export function checkRef(ref, label) {
  if (typeof ref !== 'string' || !REF_PATTERN.test(ref)) {
    throw new Error(`${label} ${JSON.stringify(ref)} is not a tag, branch or commit SHA`);
  }
  return ref;
}
