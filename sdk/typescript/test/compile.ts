import { resolve } from 'node:path';
import ts from 'typescript';

// A full TypeScript program check takes about 1.3 s on an idle machine; allow for a loaded CI host.
export const compileTimeoutMs = 60_000;

export function compileExample(source: string) {
  const filename = resolve('sdk-example.ts');
  const config = ts.readConfigFile('tsconfig.json', ts.sys.readFile);
  const parsed = ts.parseJsonConfigFileContent(config.config, ts.sys, '.');
  const options = { ...parsed.options, noEmit: true, baseUrl: resolve('.'), paths: { '@wrongendpoint/sdk': ['./src/index.ts'] } };
  const host = ts.createCompilerHost(options);
  const read = host.readFile.bind(host);
  host.readFile = path => path === filename ? source : read(path);
  return ts.getPreEmitDiagnostics(ts.createProgram([filename], options, host)).map(d => ({
    line: d.file?.fileName === filename && d.start !== undefined ? d.file.getLineAndCharacterOfPosition(d.start).line + 1 : 0,
    message: ts.flattenDiagnosticMessageText(d.messageText, '\n'),
    code: d.code,
  }));
}
