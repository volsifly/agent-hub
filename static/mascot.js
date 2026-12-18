import { Scene, HemisphereLight, DirectionalLight, OrthographicCamera, WebGLRenderer, GLTFLoader } from './mascot-three.js';

const canvas = document.getElementById('mascot');
canvas.dataset.state = 'idle';
const reduced = matchMedia('(prefers-reduced-motion: reduce)');
let state = 'idle', since = 0;
let targetX = 0, targetY = 0;
let render = () => {};

function setState(next) {
  if (state === next) return;
  canvas.dataset.state = state = next;
  since = performance.now();
  if (reduced.matches) render(since);
}

// The notebook can stay open for days. Only live queue entries indicate activity.
let tracked, timer, revision = 0;
async function readTask(path) {
  const response = await fetch('/api/tasks/' + path, { cache: 'no-store', signal: AbortSignal.timeout(6000) });
  if (!response.ok) throw Error(response.status);
  return response.json();
}

async function refresh() {
  clearTimeout(timer);
  const current = ++revision;
  if (document.hidden) return;
  try {
    const { tasks } = await readTask('unfinished');
    if (current !== revision) return;
    const active = ['running', 'retrying', 'pending']
      .map(status => tasks.find(t => t.status === status)).find(Boolean);
    if (active) {
      tracked = active.id;
      setState(active.status);
    } else if (tracked) {
      const task = await readTask(encodeURIComponent(tracked));
      if (current !== revision) return;
      tracked = null;
      setState(['done','failed'].includes(task.status) ? task.status : 'idle');
    } else if (!['done','failed'].includes(state) || performance.now() - since >= 2800) {
      setState('idle');
    }
  } catch {
    if (current === revision) setState('offline');
  } finally {
    if (current === revision) timer = setTimeout(refresh, tracked ? 1800 : 4000);
  }
}

async function start() {
  const renderer = new WebGLRenderer({ canvas, alpha: true, antialias: true });

  function sizeCanvas() {
    // Supersample fine strands on standard displays, cap the backing buffer.
    const w = canvas.clientWidth, h = canvas.clientHeight;
    renderer.setPixelRatio(Math.min(Math.max(devicePixelRatio, 1.6), 2.5, 1500/Math.max(h,1)));
    renderer.setSize(w,h,false);
    if (reduced.matches) render(performance.now());
  }
  sizeCanvas();
  new ResizeObserver(sizeCanvas).observe(canvas);
  const scene = new Scene();
  const camera = new OrthographicCamera(-.86,.86,2.887,-.062,.1,20);
  camera.position.z = 6;
  const key = new DirectionalLight(0xffeee4, 1.15);
  key.position.set(-3,5,5);
  const rim = new DirectionalLight(0xbbaaff, 3);
  rim.position.set(4,3,-4);
  const { scene: model } = await new GLTFLoader().loadAsync('/xiaoman-full.glb');
  scene.add(model, key, rim, new HemisphereLight(0xfffaff,0xffe0e8,1.1));
  const head = model.getObjectByName('Head');
  const chest = model.getObjectByName('Chest');
  const keyboard = model.getObjectByName('Keyboard');
  const face = model.getObjectByName('Face');
  const relaxed = model.getObjectByName('Relaxed');
  relaxed.visible = false;
  const awake = face.material;
  // The closed-eye atlas has two rows. Only sustained poses smile.
  const lids = relaxed.material.emissiveMap;
  lids.repeat.y = .5;
  const neck = model.getObjectByName('Neck');
  const spine = model.getObjectByName('Spine');
  const hips = model.getObjectByName('Hips');
  const pelvis = hips.position.clone();
  model.updateMatrixWorld(true);
  const vec = (x=0,y=0,z=0) => model.position.clone().set(x,y,z);
  const quat = () => model.quaternion.clone().identity();
  const pos = node => node.getWorldPosition(vec());
  const orientation = node => node.getWorldQuaternion(quat());
  const axisX = vec(1,0,0), axisY = vec(0,1,0), axisZ = vec(0,0,1);
  const delta = quat(), turn = quat();

  // Express deltas in the model's rest axes, independent of Blender bone roll.
  function joint(name) {
    const node = model.getObjectByName(name);
    const bind = orientation(node);
    const parentInv = orientation(node.parent).invert();
    return {
      node, bind,
      rotate(q) { node.quaternion.copy(parentInv).multiply(q).multiply(bind); }
    };
  }

  function makeLeg(label,sign) {
    const thigh = joint('Thigh'+label), shin = joint('Shin'+label), foot = joint('Foot'+label);
    const hip = pos(thigh.node), knee = pos(shin.node), ankle = pos(foot.node);
    const upper = knee.clone().sub(hip), lower = ankle.clone().sub(knee);
    const a = upper.length(), b = lower.length();
    upper.normalize();
    lower.normalize();
    const direction = vec(), pole = vec(), toKnee = vec(), toAnkle = vec();
    const upperTurn = quat(), lowerTurn = quat();
    // Two-link IK. Solve in model space so a weight shift doesn't slide
    // the shoes. Cancel shin rotation at the ankle to keep the sole level.
    return shift => {
      direction.copy(ankle).sub(hip).sub(shift);
      const d = Math.min(direction.length(), a+b);
      direction.normalize();
      const along = (a*a-b*b+d*d)/(2*d);
      const forward = Math.sqrt(Math.max(0,a*a-along*along));
      pole.set(.34*sign,0,1);
      pole.addScaledVector(direction,-pole.dot(direction)).normalize();
      toKnee.copy(direction).multiplyScalar(along).addScaledVector(pole,forward);
      toAnkle.copy(direction).multiplyScalar(d).sub(toKnee);
      upperTurn.setFromUnitVectors(upper,toKnee.normalize());
      lowerTurn.setFromUnitVectors(lower,toAnkle.normalize());
      thigh.rotate(upperTurn);
      shin.rotate(delta.copy(upperTurn).invert().multiply(lowerTurn));
      foot.rotate(lowerTurn.invert());
    };
  }

  // From little finger to thumb. Each value drives the three knuckles
  // with a different share of the total bend.
  const relaxedCurl = [.56,.45,.32,.21,.18];
  const cupCurl = [.61,.5,.39,.27,.42];
  const hipCurl = [.34,.22,.15,.12,.55];
  const limbs = ['L','R'].map((label,i) => {
    const sign = i ? 1 : -1;
    const arm = joint('UpperArm'+label), elbow = joint('Forearm'+label);
    const wrist = joint('Wrist'+label);
    // The rest-pose bounds sit near the hips, outside a close-up of the
    // raised hands. Both skin and nail primitives follow the same bones.
    model.getObjectByName('Palm'+label).traverse(part => {
      if (part.isSkinnedMesh) part.frustumCulled = false;
    });
    const axis = pos(wrist.node).sub(pos(elbow.node)).normalize();
    const fingers = ['Little','Ring','Middle','Index','Thumb'].map(name => ({
      bones:[1,2,3].map(k=>joint(name+k+label)), curl:0, fan:0
    }));
    return {sign,arm,elbow,wrist,axis,fingers,normal:vec(.866*sign,.5,0).normalize(),hinge:axis.clone().cross(axisZ).negate().normalize(),
      leg:makeLeg(label,sign), shoulder:arm.node.position.y,
      yaw:0, lift:0, spread:0, flex:0, palm:0, twist:0};
  });
  const shift = vec();
  const home = spine.position.y;
  const shapes = face.morphTargetDictionary;
  const arch = model.getObjectByName('MusicArch');
  const cups = ['L','R'].map(side => {
    const cup = model.getObjectByName('Headset'+side);
    return {cup, rest:cup.position.clone(), band:model.getObjectByName('Band'+side)};
  });
  // Move the cups with the head when worn. The resting pose follows the collar.
  function wearHeadphones(worn) {
    arch.visible = worn;
    cups.forEach(({cup,rest,band},i) => {
      band.visible = !worn;
      if (worn) {
        head.add(cup);
        cup.position.set(i ? .254 : -.254,.144,.085);
        cup.scale.setScalar(1.17);
      } else {
        chest.add(cup);
        cup.position.copy(rest);
        cup.scale.setScalar(1);
      }
    });
  }

  let x = 0, y = 0, last = 0, frame, pose;
  const idleStart = performance.now();
  let reach = 0;
  function smoothStep(v) {
    const k = Math.max(0, Math.min(1,v));
    return k*k*(3-2*k);
  }
  // Ease into a gesture, hold the silhouette, then release it.
  function gesture(time,start,rise,end,fall) {
    return smoothStep((time-start)/rise)*smoothStep((end-time)/fall);
  }
  function activity(now) {
    if (state !== 'idle') return state === 'running' ? 'coding' : state;
    if (reduced.matches) return 'idle';
    const phase = ((now - Math.max(idleStart,since))/1000)%36;
    if (phase < 5) return 'idle';
    if (phase < 21) return 'music';
    if (phase < 26) return 'stretch';
    return 'idle';
  }
  render = now => {
    const still = reduced.matches;
    const t = still ? 0 : now / 1000;
    const age = still ? 0 : (now - since) / 1000;
    const next = activity(now);
    if (pose !== next) {
      canvas.dataset.pose = pose = next;
      wearHeadphones(pose === 'music');
      keyboard.visible = pose === 'coding';
    }
    const music = pose === 'music', stretch = pose === 'stretch';
    const work = pose === 'coding', wait = pose === 'pending';
    const retry = pose === 'retrying', sad = pose === 'failed';
    const happy = pose === 'done', offline = pose === 'offline';
    const ease = still ? 1 : 1 - Math.exp((last-now)/85);
    const blend = (value,goal) => value + (goal-value)*ease;
    last = now;
    x = blend(x,still ? 0 : targetX);
    y = blend(y,still ? 0 : targetY);
    const phase = ((now - Math.max(idleStart,since))/1000)%36 - 21;
    const track = phase+16;
    const pulse = track*2.1;
    const nod = gesture(pulse%1,.03,.14,.64,.47);
    // Two listening phrases with a quiet break between them.
    const hold = music ? gesture(track,.38,.87,7.32,1.02)+gesture(track,9.6,.74,15.68,.88) : 0;
    const turnAway = music ? gesture(track,5.9,1.6,10.9,1.28) : 0;
    const prep = stretch ? gesture(phase,0,.26,.86,.6) : 0;
    const raised = stretch ? gesture(phase,.44,.94,4.45,.91) : 0;
    const release = stretch ? gesture(phase,0,.45,5,.55) : 0;
    reach = blend(reach,raised);
    const lean = stretch ? gesture(phase,1.05,.93,3.86,1.01) : 0;
    const glance = work ? gesture(t%6.4,4.55,.34,5.93,.5) : 0;
    const wave = Math.sin(t*13+.55*Math.sin(t*4))*(1-glance);
    const acknowledge = happy ? gesture(age,.04,.21,.76,.5) : 0;
    const settle = happy ? gesture(age,.34,.35,2.2,.8) : 0;
    const breath = Math.sin(t*1.72);
    const dip = music ? .019+.009*nod : stretch ? .011+.027*prep : work ? .022-.012*glance : .015+.003*breath;
    shift.x = blend(shift.x,work ? 0 : music ? -.065+.113*turnAway : .052-.103*reach);
    shift.y = blend(shift.y,-dip);
    shift.z = blend(shift.z,-dip*.68);
    hips.position.copy(pelvis).add(shift);
    spine.position.y = blend(spine.position.y,home+.012*reach+.006*breath);
    spine.rotation.x = blend(spine.rotation.x,.08*prep-.065*reach+(sad ? .095 : 0));
    spine.rotation.y = blend(spine.rotation.y,work ? .045 : music ? .39-.53*turnAway : .36-.43*reach+.08*settle);
    spine.rotation.z = blend(spine.rotation.z,work ? 0 : music ? -.055+.091*turnAway : .046+.124*lean);
    neck.rotation.y = blend(neck.rotation.y,(.34-.30*hold)*x+(retry ? .1*Math.sin(age*6) :
      work ? .058*Math.sin(t*3) : music ? -.18+.29*turnAway*(1-hold) : -.23+.32*lean));
    neck.rotation.x = blend(neck.rotation.x,-(.16-.1*hold)*y+(work ? .28-.3*glance+.024*Math.sin(t*6) :
      music ? .038+.095*nod : stretch ? .1*prep-.19*reach : sad || offline ? .23 : .055+.18*acknowledge-.14*settle));
    neck.rotation.z = blend(neck.rotation.z,wait ? -.115 : music ? .10*hold+.02*Math.sin(pulse*1.57) :
      sad ? -.105 : -.046-.08*lean+.013*breath);
    const blink = Math.max(0,1-Math.abs(t%3.7-3.5)*10);
    // Hold the drawn lash arc through long rests. Morph only on the way
    // in and out so the iris never collapses to a dark stripe.
    const rest = music ? gesture(track%8,2.24,.19,3.92,.24) : lean;
    const closure = offline ? 1 : Math.max(blink,rest);
    const closed = closure >= .58;
    // Keep the neutral mouth during both blinks and longer rests.
    lids.offset.y = .5;
    face.material = closed ? relaxed.material : awake;
    face.morphTargetInfluences[shapes.Blink] = closed ? 0 : closure/.58;
    face.morphTargetInfluences[shapes.Gaze] = closed ? 0 : work ? .6*x+.3*Math.sin(t*3) : x;

    limbs.forEach(limb => {
      const {sign,arm,elbow,wrist,axis,hinge} = limb;
      limb.leg(shift);
      // Rest-axis angles: shoulder yaw, lift, spread, elbow, palm, twist.
      // The left wrist rises outside the cheek before settling on the cup.
      const left = sign<0;
      let yaw=0, lift=-.018, spread=-.26, flex=.13+.025*breath, palm=.06, twist=-.23;
      if (work) {
        lift=-.661;
        spread=-.50;
        flex=.72;
        palm=.54;
        twist=1.62;
      } else if (!left) {
        const hip = 1-release;
        const arc = Math.sin(raised*Math.PI);
        yaw = -1.284*hip;
        lift += .688*hip-2.98*raised;
        spread += .068*hip+.46*arc-.01*raised;
        flex += (.955-flex)*hip+.86*arc-.105*raised;
        palm += -.57*hip+.26*lean;
        twist += -.711*hip+1.52*raised;
      } else if (left && music) {
        const arc = Math.sin(hold*Math.PI);
        yaw=1.109*hold;
        lift-=1.268*hold;
        spread+=.24*arc-.548*hold;
        flex+=1.937*hold-.025*breath*hold;
        palm-=.221*hold;
        twist-=1.06*hold;
      } else {
        lift-=.09*acknowledge;
        flex+=.16*acknowledge;
      }
      limb.yaw = blend(limb.yaw,sign*yaw);
      limb.lift = blend(limb.lift,lift);
      limb.spread = blend(limb.spread,sign*spread);
      limb.flex = blend(limb.flex,flex);
      arm.node.position.y = limb.shoulder+(left ? -.034*hold : .062*reach);
      arm.rotate(delta.setFromAxisAngle(axisY,limb.yaw)
        .multiply(turn.setFromAxisAngle(axisX,limb.lift))
        .multiply(turn.setFromAxisAngle(axisZ,limb.spread)));
      elbow.rotate(delta.setFromAxisAngle(hinge,-limb.flex));
      limb.palm = blend(limb.palm,palm);
      limb.twist = blend(limb.twist,twist);
      wrist.rotate(delta.setFromAxisAngle(hinge,limb.palm)
        .multiply(turn.setFromAxisAngle(axis,sign*limb.twist)));

      const contact = left ? hold : 1-release;
      limb.fingers.forEach((finger,i) => {
        const thumb = i===4;
        const spread = i-1.5;
        let curl = relaxedCurl[i]+.024*breath;
        let fan = -.033*spread;
        if (work) {
          // Offset index and middle strokes. Fingers lift between key presses.
          const strike = Math.max(0,wave*sign*(i===3 ? 1 : -1));
          curl = thumb ? .24 : i<2 ? .43-.06*i : .24+(i===3 ? .72 : .44)*strike;
          fan = .012*spread;
        } else {
          const grip = left ? cupCurl : hipCurl;
          curl += contact*(grip[i]-curl);
          curl *= 1-.92*raised*(left ? 0 : 1);
          fan += spread*(left ? -.012*hold : .035*contact+.104*raised);
        }
        finger.curl = blend(finger.curl,curl);
        finger.fan = blend(finger.fan,thumb ? 0 : fan);
        finger.bones.forEach((bone,k) => {
          const bend = finger.curl*(k===0 ? .54 : k===1 ? .82 : .39);
          delta.setFromAxisAngle(thumb ? limb.normal : axisZ,thumb ? sign*bend : -sign*bend);
          if (!k && !thumb) delta.multiply(turn.setFromAxisAngle(limb.normal,-sign*finger.fan));
          bone.rotate(delta);
        });
      });
    });
    renderer.render(scene,camera);
  };
  function animate(now) {
    if (now-last >= 1000/40) render(now);
    frame = requestAnimationFrame(animate);
  }
  function resume() {
    cancelAnimationFrame(frame);
    if (document.hidden) return;
    render(performance.now());
    if (!reduced.matches) frame = requestAnimationFrame(animate);
  }
  addEventListener('pointermove', e => {
    if (reduced.matches || e.pointerType === 'touch') return;
    const box = canvas.getBoundingClientRect();
    targetX = Math.tanh((e.clientX-box.left-box.width/2)/260);
    targetY = Math.tanh((box.top+box.height*.16-e.clientY)/240);
  }, {passive:true});
  document.addEventListener('pointerleave', () => { targetX = targetY = 0; });
  document.addEventListener('visibilitychange', () => { resume(); refresh(); });
  reduced.addEventListener('change', resume);
  addEventListener('task-submitted', e => {
    tracked = e.detail.id;
    setState('pending');
    refresh();
  });
  addEventListener('messages-updated', refresh);
  resume();
  canvas.classList.add('ready');
  refresh();
}

start().catch(error => console.warn('小满 3D 加载失败', error));
