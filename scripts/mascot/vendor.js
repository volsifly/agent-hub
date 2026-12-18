// npm install --no-save three@0.180.0 esbuild@0.28.2
// npx esbuild scripts/mascot/vendor.js --bundle --format=esm --minify --outfile=static/mascot-three.js
export { Scene, HemisphereLight, DirectionalLight, OrthographicCamera, WebGLRenderer } from 'three'
export { GLTFLoader } from 'three/addons/loaders/GLTFLoader.js'
