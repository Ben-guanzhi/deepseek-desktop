import '@testing-library/jest-dom/vitest'
import { expect } from 'vitest'
import * as matchers from '@testing-library/jest-dom/matchers'

// jest-dom 的 matchers（toBeInTheDocument 等）注册到 vitest 的 expect 上。
expect.extend(matchers)
