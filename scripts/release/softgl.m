// A test tool, never shipped: lets pcb-ui draw on a Mac without 3D
// acceleration (GitHub's runners) with macOS's software OpenGL renderer.
// GLFW asks for an accelerated pixel format, which such a Mac does not have;
// loaded with DYLD_INSERT_LIBRARIES, this drops that one demand.
//   clang -dynamiclib -framework Cocoa -o softgl.dylib softgl.m
#define GL_SILENCE_DEPRECATION
#import <Cocoa/Cocoa.h>
#import <objc/runtime.h>

static id (*initWithAttributes)(id, SEL, const NSOpenGLPixelFormatAttribute *);

// hasValue: the attributes followed by a value, which may be 0 like the end of
// the list.
static bool hasValue(NSOpenGLPixelFormatAttribute a) {
  switch (a) {
    case NSOpenGLPFAAuxBuffers: case NSOpenGLPFAColorSize: case NSOpenGLPFAAlphaSize:
    case NSOpenGLPFADepthSize: case NSOpenGLPFAStencilSize: case NSOpenGLPFAAccumSize:
    case NSOpenGLPFASampleBuffers: case NSOpenGLPFASamples: case NSOpenGLPFARendererID:
    case NSOpenGLPFAScreenMask: case NSOpenGLPFAOpenGLProfile:
      return true;
  }
  return false;
}

static id initWithoutAccelerated(id self, SEL cmd, const NSOpenGLPixelFormatAttribute *in) {
  NSOpenGLPixelFormatAttribute out[128];
  int n = 0;
  while (*in && n < 125) {
    NSOpenGLPixelFormatAttribute a = *in++;
    if (a != NSOpenGLPFAAccelerated) out[n++] = a;
    if (hasValue(a)) out[n++] = *in++;
  }
  out[n] = 0;
  return initWithAttributes(self, cmd, out);
}

__attribute__((constructor)) static void install(void) {
  unsetenv("DYLD_INSERT_LIBRARIES");  // not for the programs it starts
  Method m = class_getInstanceMethod([NSOpenGLPixelFormat class], @selector(initWithAttributes:));
  initWithAttributes = (void *)method_setImplementation(m, (IMP)initWithoutAccelerated);
}
