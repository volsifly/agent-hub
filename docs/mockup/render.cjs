// Local Chrome CLI + Pillow; no downloads or live services.
const fs = require('node:fs');
const path = require('node:path');
const { pathToFileURL } = require('node:url');
const { execFileSync } = require('node:child_process');
const chrome = '/usr/bin/google-chrome-stable';
const url = pathToFileURL(path.join(__dirname, 'xiaoman-light.html')).href;
const flags = ['--headless', '--no-sandbox', '--disable-dev-shm-usage', '--disable-background-networking', '--hide-scrollbars', '--force-device-scale-factor=2'];
const dom = execFileSync(chrome, [...flags, '--window-size=1440,2160', '--dump-dom', url], { encoding: 'utf8', maxBuffer: 2 ** 20 });
const attr = name => Number(dom.match(new RegExp('data-' + name + '="(\\d+)"'))?.[1]);
const height = attr('render-height');
if (!height || attr('render-width') !== 1440 || attr('tab-count') !== 10) throw new Error('Layout verification failed.');
const source = path.join(__dirname, 'xiaoman-light@2x.png');
const output = path.join(__dirname, 'xiaoman-light.png');
execFileSync(chrome, [...flags, '--window-size=1440,' + (height + 88), '--screenshot=' + source, url]);
const result = execFileSync('python3', ['-c', [
  'from PIL import Image', 'import sys,json,os', 'im=Image.open(sys.argv[1])', 'h=int(sys.argv[3])',
  'assert im.width==2880 and im.height>=h*2', 'im=im.crop((0,0,2880,h*2))', 'im.save(sys.argv[1],optimize=True)',
  'out=im.resize((1440,h),Image.Resampling.LANCZOS)', 'out.save(sys.argv[2],optimize=True)',
  'assert os.path.getsize(sys.argv[2])>51200',
  'print(json.dumps({"native_size":im.size,"final_size":out.size,"pngBytes":os.path.getsize(sys.argv[2])}))',
].join('\n'), source, output, String(height)], { encoding: 'utf8' });
const report = { renderTool: chrome, deviceScaleFactor: 2, documentWidth: attr('render-width'), documentHeight: height,
  footerBottom: attr('footer-bottom'), tabCount: attr('tab-count'), tableRows: attr('row-count'), ...JSON.parse(result) };
fs.writeFileSync(path.join(__dirname, 'render-report.json'), JSON.stringify(report, null, 2) + '\n');
console.log(JSON.stringify(report, null, 2));
