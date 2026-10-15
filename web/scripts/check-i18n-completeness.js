import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = path.dirname(fileURLToPath(import.meta.url))
const localesDir = process.argv[2] ? path.resolve(process.argv[2]) : path.join(scriptDir, '../public/locales')
const languages = Object.keys(JSON.parse(fs.readFileSync(path.join(scriptDir, '../src/lib/languages.json'), 'utf8')))
const referenceLanguage = languages[0]
const errors = []

function flatten(value, prefix = '', result = {}) {
  if (typeof value === 'string') {
    if (!value.trim()) errors.push(`${prefix}: empty translation`)
    result[prefix] = value
  } else if (value && typeof value === 'object' && !Array.isArray(value) && Object.keys(value).length) {
    for (const [key, child] of Object.entries(value)) flatten(child, prefix ? `${prefix}.${key}` : key, result)
  } else {
    errors.push(`${prefix || '(root)'}: translations must be nonempty strings or objects`)
  }
  return result
}

function variables(value) {
  return [...new Set([...value.matchAll(/\{\{\s*-?\s*([^},\s]+)(?:,[^}]*)?\s*\}\}/g)].map(match => match[1]))].sort()
}

function compareSets(reference, translated, location) {
  for (const key of reference) if (!translated.includes(key)) errors.push(`${location}: missing ${key}`)
  for (const key of translated) if (!reference.includes(key)) errors.push(`${location}: extra ${key}`)
}

try {
  const directories = fs.readdirSync(localesDir).filter(name => fs.statSync(path.join(localesDir, name)).isDirectory())
  compareSets(languages, directories, 'language registry')
  const namespaceFiles = language => fs.readdirSync(path.join(localesDir, language)).filter(file => file.endsWith('.json')).sort()
  const referenceFiles = namespaceFiles(referenceLanguage)
  const reference = new Map(referenceFiles.map(file => [file, flatten(JSON.parse(fs.readFileSync(path.join(localesDir, referenceLanguage, file), 'utf8')))]))
  for (const language of languages.slice(1)) {
    if (!directories.includes(language)) continue
    const files = namespaceFiles(language)
    compareSets(referenceFiles, files, language)
    for (const file of files.filter(file => reference.has(file))) {
      const baseline = reference.get(file)
      const translated = flatten(JSON.parse(fs.readFileSync(path.join(localesDir, language, file), 'utf8')))
      compareSets(Object.keys(baseline), Object.keys(translated), `${language}/${file}`)
      for (const key of Object.keys(baseline).filter(key => key in translated)) {
        if (JSON.stringify(variables(baseline[key])) !== JSON.stringify(variables(translated[key]))) {
          errors.push(`${language}/${file}:${key}: mismatched interpolation variables`)
        }
      }
    }
  }
  console.log(`Checking ${languages.length} registered languages, ${referenceFiles.length} namespaces`)
} catch (error) {
  errors.push(error.message)
}
if (errors.length) {
  for (const error of errors) console.error(error)
  process.exitCode = 1
} else {
  console.log('All translations are complete and consistent')
}
