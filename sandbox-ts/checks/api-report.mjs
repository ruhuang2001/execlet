import { readFileSync } from 'node:fs';
import ts from 'typescript';

function report(path) {
  const text = readFileSync(path, 'utf8').split('```ts\n')[1]?.split('```')[0];
  if (!text?.trim()) throw new Error('Missing API Extractor output in ' + path);
  const source = ts.createSourceFile('api.d.ts', text, ts.ScriptTarget.Latest, true);
  if (source.parseDiagnostics.length) throw new Error('Invalid API report in ' + path);
  const printer = ts.createPrinter({ removeComments: true });
  const print = node => printer.printNode(ts.EmitHint.Unspecified, node, source);
  const surface = new Map();
  const interfaces = new Set();
  const required = new Map();
  const add = (key, value) => {
    if (!surface.has(key)) surface.set(key, new Set());
    surface.get(key).add(value);
  };
  for (const declaration of source.statements) {
    if (ts.isEmptyStatement(declaration)) continue;
    if (ts.isExportDeclaration(declaration)) {
      if (!declaration.exportClause) {
        throw new Error('Unsupported star re-export in ' + path + '\n' + print(declaration));
      }
      if (ts.isNamedExports(declaration.exportClause)) {
        for (const item of declaration.exportClause.elements) add(item.name.text, print(item));
      } else {
        add(declaration.exportClause.name.text, print(declaration));
      }
      continue;
    }
    if (ts.isExportAssignment(declaration)) {
      add(declaration.isExportEquals ? 'export=' : 'default', print(declaration));
      continue;
    }
    if (ts.isNamespaceExportDeclaration(declaration)) {
      add('namespace:' + declaration.name.text, print(declaration));
      continue;
    }
    if (ts.isVariableStatement(declaration)) {
      const flags = declaration.declarationList.flags;
      const keyword = flags & ts.NodeFlags.Const ? 'const' : flags & ts.NodeFlags.Let ? 'let' : 'var';
      const modifiers = declaration.modifiers?.map(print).join(' ');
      for (const item of declaration.declarationList.declarations) {
        if (!ts.isIdentifier(item.name)) {
          throw new Error('Unsupported API variable in ' + path + '\n' + print(item));
        }
        add(item.name.text, `${modifiers ? modifiers + ' ' : ''}${keyword} ${print(item)};`);
      }
      continue;
    }
    const name = declaration.name?.text;
    if (!name) throw new Error('Unsupported API declaration in ' + path + '\n' + print(declaration));
    if (ts.isClassDeclaration(declaration) || ts.isInterfaceDeclaration(declaration) || ts.isEnumDeclaration(declaration)) {
      const head = source.text
        .slice(declaration.getStart(source), declaration.members.pos)
        .replace(/\s*\{\s*$/, '')
        .trim();
      add(name, head);
      if (ts.isInterfaceDeclaration(declaration)) interfaces.add(name);
      for (const member of declaration.members) {
        const key = name + '.' + (member.name?.getText(source) ?? ts.SyntaxKind[member.kind]);
        add(key, print(member));
        if (ts.isInterfaceDeclaration(declaration) && !member.questionToken) required.set(key, name);
      }
    } else {
      add(name, print(declaration));
    }
  }
  if (!surface.size) throw new Error('Empty API report in ' + path);
  return { surface, interfaces, required };
}

const before = report(process.argv[2]);
const after = report(process.argv[3]);
const problems = [];
for (const [key, signatures] of before.surface) {
  for (const signature of signatures) {
    if (!after.surface.get(key)?.has(signature)) problems.push('Removed or changed ' + key + '\n  ' + signature);
  }
}
for (const [key, name] of after.required) {
  if (!before.interfaces.has(name)) continue;
  for (const signature of after.surface.get(key)) {
    if (!before.surface.get(key)?.has(signature)) problems.push('Added required interface signature ' + key + '\n  ' + signature);
  }
}
if (problems.length) {
  console.error(problems.join('\n'));
  process.exitCode = 1;
} else {
  console.log('Preserved ' + before.surface.size + ' TypeScript declarations and members');
}
