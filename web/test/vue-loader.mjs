// Compile Vue SFCs for the client when component tests import them directly in
// Node. This is the test-only equivalent of the production Vite Vue plugin;
// styles are irrelevant to the lightweight host renderer.
import { readFile } from 'node:fs/promises'
import { fileURLToPath } from 'node:url'
import { compileScript, compileTemplate, parse } from '@vue/compiler-sfc'

export async function load(url, context, nextLoad) {
  if (url.endsWith('.css')) {
    return { format: 'module', source: '', shortCircuit: true }
  }
  if (!url.endsWith('.vue')) return nextLoad(url, context)

  const filename = fileURLToPath(url)
  const source = await readFile(filename, 'utf8')
  const { descriptor, errors } = parse(source, { filename })
  if (errors.length) throw errors[0]
  const script = compileScript(descriptor, { id: 'node-test' })
  const template = compileTemplate({
    source: descriptor.template?.content || '',
    filename,
    id: 'node-test',
    compilerOptions: { bindingMetadata: script.bindings }
  })
  if (template.errors.length) throw template.errors[0]

  const body = script.content.replace('export default', 'const __sfc_main =')
  const render = template.code.replace('export function render', 'function render')
  return {
    format: 'module',
    source: `${body}\n${render}\n__sfc_main.render = render\nexport default __sfc_main\n`,
    shortCircuit: true
  }
}
