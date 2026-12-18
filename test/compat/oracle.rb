# Reference oracle for the compatibility tests. It answers lookups with
# Hiera 3 and hiera-eyaml so their results can be recorded as expectations.
# Not part of the build: run only when recording (see compat_test.go).
#
# "eyaml" cases use the eyaml and yaml backends over the same files, as
# deployments do; only "first" lookups are recorded for them.
#
# Input (stdin): {"cases":[{"dir":..., "backend":"yaml"|"eyaml",
#   "hierarchy":[...], "scope":{...},
#   "lookups":[{"key":..., "strategy":"first"|"deep", "mergeHashArrays":bool}]}]}
# Output (stdout): {"results":[[{"found":bool,"value":<typed>,"error":str}]]}

require 'json'
require 'tmpdir'
require 'fileutils'

plugin_dir = Dir.mktmpdir('hilo-oracle')
at_exit { FileUtils.rm_rf(plugin_dir) }
enc_dir = File.join(plugin_dir, 'hiera', 'backend', 'eyaml', 'encryptors')
FileUtils.mkdir_p(enc_dir)
File.write(File.join(enc_dir, 'test.rb'), <<~RUBY)
  require 'hiera/backend/eyaml/encryptor'
  class Hiera
    module Backend
      module Eyaml
        module Encryptors
          class Test < Encryptor
            self.tag = 'TEST'
            def self.encrypt(plaintext)
              plaintext
            end
            def self.decrypt(ciphertext)
              ciphertext
            end
          end
        end
      end
    end
  end
RUBY
$LOAD_PATH.unshift(plugin_dir)

require 'hiera'
require 'hiera/backend/eyaml_backend'
Hiera::Backend::Eyaml.default_encryption_scheme = 'TEST'

NOT_FOUND = "\u0000hilo-not-found\u0000"

def enc(v)
  case v
  when nil then { 'n' => nil }
  when true, false then { 'b' => v }
  when Integer then { 'i' => v.to_s }
  when Float then { 'f' => v.to_s }
  when String then { 's' => v }
  when Hash then { 'h' => v.map { |k, x| [k.is_a?(String) ? k : k.inspect, enc(x)] } }
  when Array then { 'a' => v.map { |x| enc(x) } }
  else { 'x' => v.class.to_s }
  end
end

req = JSON.parse($stdin.read)
results = req['cases'].map do |c|
  backend = c['backend']
  config = {
    :backends => backend == 'yaml' ? ['yaml'] : ['eyaml', 'yaml'],
    :hierarchy => c['hierarchy'],
    :logger => 'noop',
    :yaml => { :datadir => c['dir'] },
    :eyaml => { :datadir => c['dir'], :extension => 'yaml' },
  }
  Hiera.new(:config => config)
  scope = c['scope']
  c['lookups'].map do |l|
    rt = if l['strategy'] == 'deep'
           { :behavior => 'deeper', :merge_hash_arrays => l['mergeHashArrays'] ? true : false }
         end
    begin
      v = Hiera::Backend.lookup(l['key'], NOT_FOUND, scope, nil, rt)
      if v.equal?(NOT_FOUND) || v == NOT_FOUND
        { 'found' => false }
      else
        { 'found' => true, 'value' => enc(v) }
      end
    rescue Exception => e
      raise if e.is_a?(Interrupt) || e.is_a?(SystemExit)
      { 'error' => "#{e.class}: #{e.message}"[0, 300] }
    end
  end
end
$stdout.write(JSON.generate({ 'results' => results }))
